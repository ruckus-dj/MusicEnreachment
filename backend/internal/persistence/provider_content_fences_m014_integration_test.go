//go:build integration

package persistence_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

const m014Release = "10000000-0000-4000-8000-000000000001"

type m014Fixture struct {
	db     *bun.DB
	cache  *persistence.ProviderCacheRepository
	source persistence.ProviderSource
}

func newM014Fixture(t *testing.T) m014Fixture {
	t.Helper()
	db := testpostgres.OpenMigratedWithRiver(t)
	cache := persistence.NewProviderCacheRepository(db)
	ctx := t.Context()
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "m014",
		Endpoint: "https://musicbrainz.example/ws/2", ConfigurationIdentity: "m014"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_config_identity','m014'),('musicbrainz_mode','self-hosted'),
		('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	return m014Fixture{db: db, cache: cache, source: source}
}

func (f m014Fixture) reserve(t *testing.T) persistence.ProviderRefreshTicket {
	t.Helper()
	ticket, err := f.cache.BeginRefresh(t.Context(), f.source.ID, "release-lookup:"+m014Release, "m014")
	if err != nil {
		t.Fatal(err)
	}
	return ticket
}

func m014Response(t *testing.T, ticket persistence.ProviderRefreshTicket, title string, at time.Time) persistence.ProviderSuccessfulResponse {
	t.Helper()
	payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":%q,"artist-credit":[{"name":"Artist","artist":{"id":"10000000-0000-4000-8000-000000000002","name":"Artist"}}],"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"10000000-0000-4000-8000-000000000003","position":1,"number":"1","title":%q,"recording":{"id":"10000000-0000-4000-8000-000000000004","title":%q}}]}],"relations":[]}`, m014Release, title, title, title))
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}})
	if err != nil {
		t.Fatal(err)
	}
	return persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: at, Revision: title,
		Payload: payload, Graph: graph, ReleaseURLRelationsIncluded: true}
}

// Each fixture owns an isolated database, so complete table snapshots also catch
// unexpected writes to other rows and to the artwork lookup companion.
func (f m014Fixture) snapshot(t *testing.T) map[string]string {
	t.Helper()
	result := make(map[string]string)
	for _, table := range []string{"provider_response_cache", "provider_source_entity",
		"provider_source_entity_change", "provider_release", "provider_artist", "provider_recording",
		"provider_release_artist_credit", "provider_release_track",
		"provider_source_release_artist_credit", "provider_source_release_track"} {
		var rows string
		query := `SELECT COALESCE(jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)::text), '[]'::jsonb)::text FROM ` + table + ` row_data`
		if err := f.db.NewRaw(query).Scan(t.Context(), &rows); err != nil {
			t.Fatalf("snapshot %s: %v", table, err)
		}
		result[table] = rows
	}
	return result
}

func (f m014Fixture) assertAccepted(t *testing.T, ticket persistence.ProviderRefreshTicket, title string, at time.Time) {
	t.Helper()
	var name string
	var revision, accepted, signals int64
	var checked time.Time
	if err := f.db.NewRaw(`SELECT name, content_revision, last_successful_check_at FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, m014Release).
		Scan(t.Context(), &name, &revision, &checked); err != nil {
		t.Fatalf("read release content state: %v", err)
	}
	if err := f.db.NewRaw(`SELECT accepted_generation FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
		f.source.ID, ticket.CacheKey).Scan(t.Context(), &accepted); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT count(*) FROM provider_source_entity_change WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		f.source.ID, m014Release).Scan(t.Context(), &signals); err != nil {
		t.Fatal(err)
	}
	if name != title || revision != 1 || !checked.Equal(at) || accepted != ticket.Generation || signals != 1 {
		t.Fatalf("accepted state: name=%q revision=%d checked=%v accepted=%d changes=%d; want %q, 1, %v, %d, 1",
			name, revision, checked, accepted, signals, title, at, ticket.Generation)
	}
}

func TestM014ReservedGenerationsFenceAllContentWrites(t *testing.T) {
	for _, staleFirst := range []bool{true, false} {
		name := "stale_after_latest"
		if staleFirst {
			name = "stale_before_latest"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newM014Fixture(t)
			older, newer := f.reserve(t), f.reserve(t)
			if newer.Generation <= older.Generation {
				t.Fatalf("generations not increasing: %d, %d", older.Generation, newer.Generation)
			}
			at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			stale := m014Response(t, older, "stale", at.Add(24*time.Hour))
			latest := m014Response(t, newer, "latest", at)
			applyStale := func() {
				before := f.snapshot(t)
				if err := f.cache.ApplySuccessfulResponse(t.Context(), stale); err == nil {
					t.Fatal("stale generation accepted")
				}
				if after := f.snapshot(t); !reflect.DeepEqual(before, after) {
					t.Fatalf("stale generation changed persisted state:\nbefore=%v\nafter=%v", before, after)
				}
			}
			if staleFirst {
				applyStale()
			}
			if err := f.cache.ApplySuccessfulResponse(t.Context(), latest); err != nil {
				t.Fatalf("apply latest: %v", err)
			}
			f.assertAccepted(t, newer, "latest", at)
			if !staleFirst {
				applyStale()
				f.assertAccepted(t, newer, "latest", at)
			}
		})
	}
}

func TestM014AcceptedTicketReplayDoesNotAdvanceFreshness(t *testing.T) {
	t.Parallel()
	f := newM014Fixture(t)
	ticket := f.reserve(t)
	at := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	response := m014Response(t, ticket, "original", at)
	if err := f.cache.ApplySuccessfulResponse(t.Context(), response); err != nil {
		t.Fatal(err)
	}
	f.assertAccepted(t, ticket, "original", at)
	before := f.snapshot(t)
	response.FetchedAt = at.Add(48 * time.Hour)
	if err := f.cache.ApplySuccessfulResponse(t.Context(), response); err != nil {
		t.Fatalf("replay accepted ticket: %v", err)
	}
	if after := f.snapshot(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("replay changed persisted state:\nbefore=%v\nafter=%v", before, after)
	}
	f.assertAccepted(t, ticket, "original", at)
}

func TestM014ChangeInsertFailureRollsBackEntireResponse(t *testing.T) {
	t.Parallel()
	f := newM014Fixture(t)
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	initial := f.reserve(t)
	if err := f.cache.ApplySuccessfulResponse(t.Context(), m014Response(t, initial, "original", at)); err != nil {
		t.Fatal(err)
	}
	f.assertAccepted(t, initial, "original", at)
	next := f.reserve(t)
	before := f.snapshot(t)
	// This fixture has its own database; the trigger cannot affect other tests.
	if _, err := f.db.ExecContext(t.Context(), `CREATE FUNCTION m014_reject_change() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'm014 injected change insert failure'; END $$;
		CREATE TRIGGER m014_reject_change BEFORE INSERT ON provider_source_entity_change
		FOR EACH ROW EXECUTE FUNCTION m014_reject_change()`); err != nil {
		t.Fatal(err)
	}
	err := f.cache.ApplySuccessfulResponse(t.Context(), m014Response(t, next, "changed", at.Add(time.Hour)))
	if err == nil || !strings.Contains(err.Error(), "m014 injected change insert failure") {
		t.Fatalf("expected injected change insert failure, got %v", err)
	}
	if after := f.snapshot(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("failed change insert left partial writes:\nbefore=%v\nafter=%v", before, after)
	}
	f.assertAccepted(t, initial, "original", at)
}

func TestM014ContentFirstEqualClearAndRevert(t *testing.T) {
	t.Parallel()
	f := newM014Fixture(t)
	at := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)

	response := func(ticket persistence.ProviderRefreshTicket, genres string, clearCredits bool, checkedAt time.Time) persistence.ProviderSuccessfulResponse {
		t.Helper()
		result := m014Response(t, ticket, "Album", checkedAt)
		wire := strings.Replace(string(result.Payload), `"title":"Album","artist-credit"`,
			`"title":"Album","genres":`+genres+`,"artist-credit"`, 1)
		if clearCredits {
			wire = strings.Replace(wire, `"artist-credit":[{"name":"Artist","artist":{"id":"10000000-0000-4000-8000-000000000002","name":"Artist"}}]`, `"artist-credit":[]`, 1)
		}
		result.Payload = json.RawMessage(wire)
		var err error
		result.Graph, err = service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: result.Payload}})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	readState := func(wantRevision, wantChanges int64, wantTime time.Time, wantCredits int) {
		t.Helper()
		var revision, changes int64
		var checked time.Time
		var creditCount int
		if err := f.db.NewRaw(`SELECT content_revision,last_successful_check_at FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, m014Release).
			Scan(t.Context(), &revision, &checked); err != nil {
			t.Fatal(err)
		}
		if err := f.db.NewRaw(`SELECT count(*) FROM provider_source_entity_change
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, m014Release).Scan(t.Context(), &changes); err != nil {
			t.Fatal(err)
		}
		if err := f.db.NewRaw(`SELECT count(*) FROM provider_source_release_artist_credit WHERE provider_source_id=?`, f.source.ID).
			Scan(t.Context(), &creditCount); err != nil {
			t.Fatal(err)
		}
		if revision != wantRevision || changes != wantChanges || !checked.Equal(wantTime) || creditCount != wantCredits {
			t.Fatalf("state revision=%d changes=%d checked=%v credits=%d; want %d %d %v %d",
				revision, changes, checked, creditCount, wantRevision, wantChanges, wantTime, wantCredits)
		}
	}
	apply := func(r persistence.ProviderSuccessfulResponse) {
		t.Helper()
		if err := f.cache.ApplySuccessfulResponse(t.Context(), r); err != nil {
			t.Fatalf("apply generation %d: %v", r.Ticket.Generation, err)
		}
	}
	// Only the explicitly permitted freshness and acceptance columns may change.
	equalSnapshot := func() map[string]string {
		t.Helper()
		result := f.snapshot(t)
		for table, excluded := range map[string]string{
			"provider_source_entity":  ` - 'last_successful_check_at'`,
			"provider_response_cache": ` - 'accepted_generation' - 'accepted_payload_sha256'`,
		} {
			query := `SELECT COALESCE(jsonb_agg(to_jsonb(row_data)` + excluded + ` ORDER BY to_jsonb(row_data)::text), '[]'::jsonb)::text FROM ` + table + ` row_data`
			var data string
			if err := f.db.NewRaw(query).Scan(t.Context(), &data); err != nil {
				t.Fatal(err)
			}
			result[table] = data
		}
		return result
	}
	const rock = `{"id":"20000000-0000-4000-8000-000000000001","name":"rock","count":2}`
	const jazz = `{"id":"20000000-0000-4000-8000-000000000002","name":"jazz","count":1}`
	const rockJazz = "[" + rock + "," + jazz + "]"
	const jazzRock = "[" + jazz + "," + rock + "]"
	first := response(f.reserve(t), rockJazz, false, at)
	apply(first)
	readState(1, 1, at, 1)

	second := response(f.reserve(t), jazzRock, false, at.Add(time.Hour))
	second.Revision = "different transport revision"
	beforeEqual := equalSnapshot() // reservation changes generation and fetch order
	apply(second)
	readState(1, 1, at.Add(time.Hour), 1)
	if after := equalSnapshot(); !reflect.DeepEqual(beforeEqual, after) {
		t.Fatalf("equal content churned projection, raw, evidence, cache or edges:\nbefore=%v\nafter=%v", beforeEqual, after)
	}
	var accepted int64
	var originalWire bool
	if err := f.db.NewRaw(`SELECT accepted_generation,payload=?::jsonb FROM provider_response_cache
		WHERE provider_source_id=? AND cache_key=?`, string(first.Payload), f.source.ID, first.Ticket.CacheKey).
		Scan(t.Context(), &accepted, &originalWire); err != nil {
		t.Fatal(err)
	}
	if accepted != second.Ticket.Generation || !originalWire {
		t.Fatalf("equal response: accepted generation=%d original wire retained=%v", accepted, originalWire)
	}

	// A rejected current generation must not advance freshness or change anything.
	invalidTicket := f.reserve(t)
	invalid := response(invalidTicket, rockJazz, false, at.Add(2*time.Hour))
	invalid.Payload = json.RawMessage(`{"id":"10000000-0000-4000-8000-000000000099","title":"wrong"}`)
	beforeInvalid := f.snapshot(t)
	if err := f.cache.ApplySuccessfulResponse(t.Context(), invalid); err == nil {
		t.Fatal("invalid lookup accepted")
	}
	if after := f.snapshot(t); !reflect.DeepEqual(beforeInvalid, after) {
		t.Fatalf("invalid attempt changed state:\nbefore=%v\nafter=%v", beforeInvalid, after)
	}
	readState(1, 1, at.Add(time.Hour), 1)

	third := response(f.reserve(t), rockJazz, true, at.Add(3*time.Hour))
	apply(third)
	readState(2, 2, at.Add(3*time.Hour), 0)
	fourth := response(f.reserve(t), rockJazz, false, at.Add(4*time.Hour))
	apply(fourth)
	readState(3, 3, at.Add(4*time.Hour), 1)
	var revisions []int64
	if err := f.db.NewRaw(`SELECT content_revision FROM provider_source_entity_change
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=? ORDER BY content_revision`,
		f.source.ID, m014Release).Scan(t.Context(), &revisions); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(revisions, []int64{1, 2, 3}) {
		t.Fatalf("durable change revisions = %v, want [1 2 3]", revisions)
	}
}
