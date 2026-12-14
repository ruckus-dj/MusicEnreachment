//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzReservationConcurrentAcceptancePostgreSQL(t *testing.T) {
	t.Parallel()
	for _, acceptFirst := range []bool{true, false} {
		name := "reservation commits before acceptance"
		if acceptFirst {
			name = "acceptance commits before reservation"
		}
		t.Run(name, func(t *testing.T) {
			db := testpostgres.OpenMigrated(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			repo, source := seedMusicBrainzMergeSource(t, ctx, db)
			mbid := uuid.NewString()
			key := "artist-lookup:" + mbid
			payload := json.RawMessage(`{"id":"` + mbid + `","name":"Artist","sort-name":"Artist"}`)
			graph := ProviderGraph{
				Artists: []ProviderArtist{{ID: uuid.New(), ProviderKey: mbid, Name: "Artist", RawSource: payload}},
				Entities: []ProviderSourceEntity{{
					Kind: "artist", ProviderKey: mbid, Name: "Artist", Fields: payload, RawSource: payload, Authority: 3, Complete: true,
				}},
			}
			begin := func() ProviderRefreshTicket {
				t.Helper()
				ticket, err := repo.BeginRefresh(ctx, source.ID, key, source.ConfigurationIdentity)
				if err != nil {
					t.Fatal(err)
				}
				return ticket
			}
			response := ProviderSuccessfulResponse{Ticket: begin(), FetchedAt: time.Now(), Payload: payload, Graph: graph}
			if err := repo.ApplySuccessfulResponse(ctx, response); err != nil {
				t.Fatal(err)
			}
			musicBrainzMergeTestExec(t, ctx, db)(`UPDATE provider_source_entity
				SET last_successful_check_at=now()-interval '100 years' WHERE provider_source_id=? AND provider_key=?`, source.ID, mbid)
			response.Ticket = begin()
			reserve := func(repo *ProviderCacheRepository) (ProviderRefreshTicket, bool, error) {
				return repo.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "artist", mbid, MusicBrainzReserveTTL)
			}
			if acceptFirst {
				revisions := func() (int64, int64) {
					t.Helper()
					var graph, evidence int64
					if err := db.NewRaw(`SELECT
						(SELECT revision FROM musicbrainz_graph_revision WHERE provider_id=? AND entity_kind='artist' AND provider_key=?),
						(SELECT revision FROM musicbrainz_evidence_revision WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?)`,
						source.ProviderID, mbid, source.ID, mbid).Scan(ctx, &graph, &evidence); err != nil {
						t.Fatal(err)
					}
					return graph, evidence
				}
				var committedGraph, committedEvidence int64
				hook := reservationBeforeQuery{
					needle: "INSERT INTO provider_response_cache",
					run: func() {
						if err := repo.ApplySuccessfulResponse(ctx, response); err != nil {
							t.Fatalf("accept while the due reservation is in flight: %v", err)
						}
						committedGraph, committedEvidence = revisions()
					},
				}
				ticket, fresh, err := reserve(NewProviderCacheRepository(db.WithQueryHook(&hook)))
				if hook.run != nil || err != nil || !fresh || ticket != (ProviderRefreshTicket{}) {
					t.Fatalf("obsolete due decision returned ticket=%+v fresh=%v err=%v", ticket, fresh, err)
				}
				if graph, evidence := revisions(); graph != committedGraph || evidence != committedEvidence {
					t.Fatalf("fresh retry changed graph/evidence revisions: %d/%d, want %d/%d", graph, evidence, committedGraph, committedEvidence)
				}
			} else {
				hook := reservationBeforeQuery{
					needle: "UPDATE provider_response_cache SET accepted_generation=generation",
					run: func() {
						ticket, fresh, err := reserve(repo)
						if err != nil || fresh || ticket.Generation != response.Ticket.Generation+1 {
							t.Fatalf("reserve while response is in flight: ticket=%+v fresh=%v err=%v", ticket, fresh, err)
						}
					},
				}
				err := NewProviderCacheRepository(db.WithQueryHook(&hook)).ApplySuccessfulResponse(ctx, response)
				// The conflicting write aborts the first snapshot; the retry
				// rejects the ticket before attempting another acceptance.
				if hook.run != nil || err == nil || !strings.Contains(err.Error(), "refresh generation is stale") {
					t.Fatalf("superseded response accepted: %v", err)
				}
			}
			var generation, accepted int64
			if err := db.NewRaw(`SELECT generation,accepted_generation FROM provider_response_cache
				WHERE provider_source_id=? AND cache_key=?`, source.ID, key).Scan(ctx, &generation, &accepted); err != nil {
				t.Fatal(err)
			}
			wantGeneration, wantAccepted := response.Ticket.Generation, response.Ticket.Generation
			if !acceptFirst {
				wantGeneration++
				wantAccepted--
			}
			if generation != wantGeneration || accepted != wantAccepted {
				t.Fatalf("cache generation=%d accepted=%d, want %d/%d", generation, accepted, wantGeneration, wantAccepted)
			}
		})
	}
}

func TestMusicBrainzReservationFreshRevalidatesInboundReplacementPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	old, target := uuid.New(), uuid.NewString()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	reserve := func(repo *ProviderCacheRepository) (ProviderRefreshTicket, bool, error) {
		return repo.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "release", target, MusicBrainzReserveTTL)
	}

	// No projection or inbound issue is an intentional no-op, not an
	// implicit acquisition. Repeat it without allocating sparse revisions.
	for range 2 {
		if ticket, fresh, err := reserve(repo); err != nil || !fresh || ticket != (ProviderRefreshTicket{}) {
			t.Fatalf("empty fresh reservation: ticket=%+v fresh=%v err=%v", ticket, fresh, err)
		}
	}
	var churn bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM musicbrainz_graph_revision WHERE provider_id=?)
		OR EXISTS (SELECT 1 FROM musicbrainz_evidence_revision WHERE provider_source_id=?)
		OR EXISTS (SELECT 1 FROM provider_response_cache WHERE provider_source_id=?)`, source.ProviderID, source.ID, source.ID).
		Scan(ctx, &churn); err != nil || churn {
		t.Fatalf("empty fresh reservation changed rows: %v, %v", churn, err)
	}
	hook := reservationBeforeQuery{needle: "SELECT NOT EXISTS (\n\t\tSELECT 1 FROM unnest", run: func() {
		exec(`INSERT INTO musicbrainz_lookup_issue
			(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
			VALUES (?,?,'release',?,'replacement_pending',?::uuid,now(),1,1)`, source.ID, source.ConfigurationIdentity, old, target)
	}}
	ticket, fresh, err := reserve(NewProviderCacheRepository(db.WithQueryHook(&hook)))
	if hook.run != nil || err != nil || fresh || ticket.Generation != 1 {
		t.Fatalf("new inbound replacement ignored: ticket=%+v fresh=%v err=%v", ticket, fresh, err)
	}
}

func TestMusicBrainzReservationRevalidatesPreviouslyAbsentAliasPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newEligibilityFixture(t, "artist")
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	f.ctx = ctx
	f.old = uuid.New() // No provider-wide registry row or graph revision for this card.
	f.exec(t, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	f.exec(t, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,name,authority,fetch_order,complete,content_revision,last_successful_check_at)
		VALUES (?,?,'artist',?,'old',3,1,true,1,now()-interval '100 years')`, f.source, f.provider, f.old.String())

	hook := reservationBeforeQuery{needle: "INSERT INTO provider_response_cache", run: func() {
		if err := f.alias(f.db); err != nil {
			t.Fatal(err)
		}
	}}
	repo := NewProviderCacheRepository(f.db.WithQueryHook(&hook))
	ticket, fresh, err := repo.ReserveMusicBrainzCardIfNeeded(ctx, f.source, "config", "artist", f.old.String(), MusicBrainzReserveTTL)
	if hook.run != nil || err != nil || !fresh || ticket != (ProviderRefreshTicket{}) {
		t.Fatalf("new alias ignored: ticket=%+v fresh=%v err=%v", ticket, fresh, err)
	}
	var exists bool
	if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_response_cache WHERE provider_source_id=?)`, f.source).
		Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("stale generation survived alias insertion: %v, %v", exists, err)
	}
}

func TestMusicBrainzReservationRevalidatesInboundReleaseRetirementPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, source := seedMusicBrainzMergeSource(t, ctx, db)
	old, target, oldRow := uuid.New(), uuid.NewString(), uuid.New()
	_, local, _ := seedEligibilityCatalog(t, db, ctx)
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'old')`, oldRow, source.ProviderID, old.String())
	exec(`INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method) VALUES (?,?,?,'manual')`, source.ProviderID, oldRow, local)
	exec(`INSERT INTO musicbrainz_manual_release_receipt
		(request_id,provider_id,source_id,configuration_identity,local_release_id,retired_mbid,target_mbid,preview_digest,intent)
		VALUES (?,?,?,?,?,?,?::uuid,?,'{}'::jsonb)`, uuid.New(), source.ProviderID, source.ID, source.ConfigurationIdentity, local, old, target, strings.Repeat("a", 64))
	exec(`INSERT INTO musicbrainz_lookup_issue
		(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
		VALUES (?,?,'release',?,'replacement_pending',?::uuid,now(),1,1)`, source.ID, source.ConfigurationIdentity, old, target)

	hook := reservationBeforeQuery{needle: "INSERT INTO provider_response_cache", run: func() {
		// Retirement becomes effective without changing the receipt or issue.
		exec(`DELETE FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, source.ProviderID, oldRow)
	}}
	repo := NewProviderCacheRepository(db.WithQueryHook(&hook))
	ticket, fresh, err := repo.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "release", target, MusicBrainzReserveTTL)
	if hook.run != nil || err != nil || !fresh || ticket != (ProviderRefreshTicket{}) {
		t.Fatalf("withdrawn inbound retirement ignored: ticket=%+v fresh=%v err=%v", ticket, fresh, err)
	}
	var churn bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_response_cache WHERE provider_source_id=?)
		OR EXISTS (SELECT 1 FROM musicbrainz_graph_revision WHERE provider_id=? AND provider_key=?)`,
		source.ID, source.ProviderID, target).Scan(ctx, &churn); err != nil || churn {
		t.Fatalf("stale reservation leaked rows: %v, %v", churn, err)
	}
}

// Interleave real transactions on separate connections, after the outer
// transaction's decision and just before its guarded statement.
type reservationBeforeQuery struct {
	needle string
	run    func()
}

func (h *reservationBeforeQuery) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if h.run != nil && strings.Contains(event.Query, h.needle) {
		run := h.run
		h.run = nil
		run()
	}
	return ctx
}

func (*reservationBeforeQuery) AfterQuery(context.Context, *bun.QueryEvent) {}
