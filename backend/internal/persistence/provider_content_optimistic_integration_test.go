//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

// The raw writer deliberately bypasses application advisory locks. It runs after
// the card was read, but before the response can claim the accepted cache.
type optimisticCardHook struct {
	db       *bun.DB
	sourceID interface{}
	rollback bool
	reads    int
	locked   bool
	err      error
}

func (*optimisticCardHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *optimisticCardHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	query := strings.ToLower(event.Query)
	if event.Err != nil || !strings.Contains(query, "select fields, content_revision") ||
		!strings.Contains(query, "provider_source_entity") {
		return
	}
	h.reads++
	h.locked = strings.Contains(query, "for update") || strings.Contains(query, "for share") ||
		strings.Contains(query, "for no key update") || strings.Contains(query, "for key share")
	writer, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := h.db.BeginTx(writer, &sql.TxOptions{})
	if err != nil {
		h.err = err
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(writer, `UPDATE provider_source_entity
		SET fields=jsonb_set(fields, '{optimistic_external}', '"external"'::jsonb),
		    last_successful_check_at=last_successful_check_at + interval '1 second'
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, h.sourceID, m014Release)
	if err != nil {
		h.err = err
		return
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		h.err = fmt.Errorf("independent update affected %d rows: %v", rows, err)
		return
	}
	if !h.rollback {
		h.err = tx.Commit()
	}
}

func TestProviderContentOptimisticConcurrentCardWrite(t *testing.T) {
	for _, changed := range []bool{false, true} {
		for _, rollback := range []bool{false, true} {
			t.Run(fmt.Sprintf("changed=%t/rollback=%t", changed, rollback), func(t *testing.T) {
				t.Parallel()
				f := newM014Fixture(t)
				at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
				initial := m014Response(t, f.reserve(t), "original", at)
				if _, err := f.cache.ApplySuccessfulResponseWithAcceptedPayload(t.Context(), initial); err != nil {
					t.Fatal(err)
				}
				const otherID = "20000000-0000-4000-8000-000000000001"
				otherTicket, err := f.cache.BeginRefresh(t.Context(), f.source.ID, "release-lookup:"+otherID, "m014")
				if err != nil {
					t.Fatal(err)
				}
				other := m014Response(t, otherTicket, "other", at)
				other.Payload = json.RawMessage(strings.ReplaceAll(string(other.Payload), m014Release, otherID))
				other.Graph, err = service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: other.Payload}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.cache.ApplySuccessfulResponseWithAcceptedPayload(t.Context(), other); err != nil {
					t.Fatal(err)
				}
				readOther := func() string {
					t.Helper()
					var state string
					if err := f.db.NewRaw(`SELECT to_jsonb(e)::text FROM provider_source_entity e
						WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, otherID).
						Scan(t.Context(), &state); err != nil {
						t.Fatal(err)
					}
					return state
				}
				otherBefore := readOther()
				ticket := f.reserve(t)
				title := "original"
				if changed {
					title = "changed"
				}
				response := m014Response(t, ticket, title, at.Add(time.Hour))
				hook := &optimisticCardHook{db: f.db, sourceID: f.source.ID, rollback: rollback}
				repo := persistence.NewProviderCacheRepository(f.db.WithQueryHook(hook))
				accepted, err := repo.ApplySuccessfulResponseWithAcceptedPayload(t.Context(), response)
				wantReads := 3
				if rollback {
					wantReads = 1
				}
				if hook.reads != wantReads || hook.locked || hook.err != nil {
					t.Fatalf("inspections=%d card lock=%t independent update error=%v", hook.reads, hook.locked, hook.err)
				}
				if after := readOther(); after != otherBefore {
					t.Fatalf("unrelated card changed: before=%s after=%s", otherBefore, after)
				}
				if rollback {
					if err != nil || len(accepted) == 0 {
						t.Fatalf("rolled-back concurrent update rejected: payload=%s err=%v", accepted, err)
					}
					var matches bool
					expected := initial.Payload
					if changed {
						expected = response.Payload
					}
					if e := f.db.NewRaw(`SELECT ?::jsonb = ?::jsonb`, string(accepted), string(expected)).Scan(t.Context(), &matches); e != nil || !matches {
						t.Fatalf("rollback accepted wrong payload: got=%s want=%s error=%v", accepted, expected, e)
					}
					return
				}
				if err == nil {
					t.Fatalf("stale decision accepted: %s", accepted)
				}
				var generation int64
				var retained bool
				if e := f.db.NewRaw(`SELECT accepted_generation, payload=?::jsonb FROM provider_response_cache
					WHERE provider_source_id=? AND cache_key=?`, string(initial.Payload), f.source.ID, ticket.CacheKey).
					Scan(t.Context(), &generation, &retained); e != nil {
					t.Fatal(e)
				}
				if generation != initial.Ticket.Generation || !retained {
					t.Fatalf("stale decision changed accepted cache: generation=%d retained=%t", generation, retained)
				}
				retry := m014Response(t, f.reserve(t), title, at.Add(2*time.Hour))
				if got, e := f.cache.ApplySuccessfulResponseWithAcceptedPayload(t.Context(), retry); e != nil || len(got) == 0 {
					t.Fatalf("fresh retry failed: payload=%s err=%v", got, e)
				}
				if after := readOther(); after != otherBefore {
					t.Fatalf("fresh retry changed unrelated card: before=%s after=%s", otherBefore, after)
				}
			})
		}
	}
}
