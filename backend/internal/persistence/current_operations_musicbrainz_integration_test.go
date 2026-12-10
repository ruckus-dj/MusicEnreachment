//go:build integration

package persistence_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

const currentMusicBrainzTestConfig = "current-musicbrainz-test"

type currentMusicBrainzTestFixture struct {
	t    *testing.T
	db   *bun.DB
	repo *persistence.SetupManagerRepository
	src  uuid.UUID
	now  time.Time
}

func newCurrentMusicBrainzTestFixture(t *testing.T) currentMusicBrainzTestFixture {
	t.Helper()
	db := testpostgres.OpenMigratedWithRiver(t)
	f := currentMusicBrainzTestFixture{
		t: t, db: db, repo: persistence.NewSetupManagerRepository(db),
		src: uuid.New(), now: time.Now().UTC().Truncate(time.Second),
	}
	provider := uuid.New()
	f.exec(`INSERT INTO provider(id,code) VALUES(?,'musicbrainz')`, provider)
	f.exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES(?,?,'current-operations','https://musicbrainz.example/ws/2',?)`, f.src, provider, currentMusicBrainzTestConfig)
	f.setConfig(currentMusicBrainzTestConfig)
	return f
}

func (f currentMusicBrainzTestFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f currentMusicBrainzTestFixture) setConfig(identity string) {
	f.t.Helper()
	f.exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, identity)
}

func (f currentMusicBrainzTestFixture) providerOp(kind, key, identity, state string, explicit bool, created time.Time) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO operation(id,kind,state,stage,provider_source_id,provider_configuration_identity,
			provider_cache_key,provider_explicit_refresh,input_snapshot,created_at,finished_at,safe_error)
		VALUES(?,?,?,?,?,?,?,?,'{}',?,CASE WHEN ? IN ('failed','succeeded') THEN ?::timestamptz END,
			CASE WHEN ?='failed' THEN 'provider lookup failed' END)`,
		id, kind, state, state, f.src, identity, key, explicit, created, state, created.Add(time.Second), state)
	return id
}

func (f currentMusicBrainzTestFixture) assertCurrent(status string, want ...uuid.UUID) {
	f.t.Helper()
	rows, total, err := f.repo.ListCurrentOperations(f.t.Context(), persistence.CurrentOperationsFilter{Status: status})
	got := make(map[uuid.UUID]bool, len(rows))
	for _, row := range rows {
		got[row.ID] = true
	}
	if err != nil || len(rows) != len(want) || total != len(want) {
		f.t.Fatalf("current %s: total=%d ids=%v err=%v; want %v", status, total, got, err, want)
	}
	for _, id := range want {
		if !got[id] {
			f.t.Fatalf("current %s: ids=%v; want %v", status, got, want)
		}
	}
}

func TestCurrentOperationsMusicBrainzAttributedFailure(t *testing.T) {
	t.Parallel()
	f := newCurrentMusicBrainzTestFixture(t)
	const kind, key = "provider_release_search", "release-search:0:10:example"
	child := f.providerOp(kind, key, currentMusicBrainzTestConfig, "failed", false, f.now)
	independent := f.providerOp(kind, key, currentMusicBrainzTestConfig, "failed", false, f.now)
	parent, parentFinished := uuid.New(), f.now.Add(2*time.Second)
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,created_at,finished_at,safe_error)
		VALUES(?,'matching_evaluation_v1','failed','failed','{}',?,?,'matching failed')`, parent, f.now, parentFinished)
	f.exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
			grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state,fence_version)
		VALUES(?,?,?,?, '{"mode":"automatic"}',1,1,?,?,'test','failed',2)`,
		parent, parent, parent.String(), make([]byte, 32), f.src, currentMusicBrainzTestConfig)
	f.exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key,terminal_outcome,settled_at,parent_failure_at)
		VALUES(?,?,?,'failed',?,?),(?,?,?,'failed',?,NULL)`,
		parent, child, key, f.now.Add(time.Second), parentFinished,
		parent, independent, key, f.now.Add(time.Second))
	f.assertCurrent("failed", parent, independent)
	f.assertCurrent("all", parent, independent)

	f.exec(`UPDATE matching_run SET state='running' WHERE id=?`, parent)
	f.exec(`UPDATE operation SET state='running',stage='running',finished_at=NULL,safe_error=NULL,attempt=2 WHERE id=?`, parent)
	f.assertCurrent("failed", child, independent)

	replacement := f.providerOp(kind, key, currentMusicBrainzTestConfig, "queued", false, f.now.Add(3*time.Second))
	f.exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES(?,?,?)`, parent, replacement, key)
	f.assertCurrent("failed", independent)
	f.assertCurrent("all", parent, replacement, independent)

	recoveredAt := f.now.Add(4 * time.Second)
	f.exec(`UPDATE operation SET state='succeeded',stage='provider_response_saved',finished_at=? WHERE id=?`, recoveredAt, replacement)
	f.exec(`UPDATE matching_provider_dependency SET terminal_outcome='succeeded',settled_at=?
		WHERE parent_run_id=? AND request_id=?`, recoveredAt, parent, replacement)
	f.assertCurrent("failed", independent)

	// A later failure of the original provider operation was not attributed to
	// the historical parent failure, even though its request ID is unchanged.
	f.exec(`UPDATE operation SET attempt=2,finished_at=? WHERE id=?`, recoveredAt.Add(time.Second), child)
	f.assertCurrent("failed", child, independent)
}

func TestCurrentOperationsMusicBrainzExactRecovery(t *testing.T) {
	t.Parallel()
	f := newCurrentMusicBrainzTestFixture(t)
	const kind = "provider_artist_lookup"
	mbid := uuid.NewString()
	key := "artist-lookup:" + mbid
	failed := f.providerOp(kind, key, currentMusicBrainzTestConfig, "failed", false, f.now)
	explicit := f.providerOp(kind, key, currentMusicBrainzTestConfig, "failed", true, f.now)
	obsolete := f.providerOp(kind, key, "older-config", "failed", false, f.now)
	otherKey := f.providerOp(kind, "artist-lookup:"+uuid.NewString(), currentMusicBrainzTestConfig, "failed", false, f.now)

	cache := persistence.NewProviderCacheRepository(f.db)
	ctx := t.Context()
	body := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Artist","sort-name":"Artist"}`, mbid))
	graph, err := service.NormalizeMusicBrainzArtistLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: body}})
	if err != nil {
		t.Fatal(err)
	}
	reserve := func() persistence.ProviderRefreshTicket {
		t.Helper()
		ticket, err := cache.BeginRefresh(ctx, f.src, key, currentMusicBrainzTestConfig)
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	accept := func(ticket persistence.ProviderRefreshTicket, fetchedAt time.Time) {
		t.Helper()
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: fetchedAt, Payload: body, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
	}
	staleFetchAt := f.now.Add(-time.Minute)
	accept(reserve(), staleFetchAt)
	reserved := reserve()
	f.assertCurrent("failed", failed, explicit, obsolete, otherKey)

	newer := f.providerOp(kind, key, currentMusicBrainzTestConfig, "queued", false, f.now.Add(3*time.Second))
	f.assertCurrent("all", newer, explicit, obsolete, otherKey)
	f.exec(`UPDATE operation SET state='succeeded',stage='provider_cache_reused',finished_at=? WHERE id=?`, f.now.Add(4*time.Second), newer)
	f.assertCurrent("failed", failed, explicit, obsolete, otherKey)

	latestFailure := f.providerOp(kind, key, currentMusicBrainzTestConfig, "failed", false, f.now.Add(3*time.Second))
	f.assertCurrent("failed", latestFailure, explicit, obsolete, otherKey)

	// An unchanged authoritative success recovers the failure even though the
	// payload's fetched_at remains old. Another reservation is not a failure.
	accept(reserved, f.now.Add(5*time.Second))
	reserve()
	cached, err := cache.GetCachedResponse(ctx, f.src, key)
	if err != nil || cached == nil || cached.FetchedAt == nil || !cached.FetchedAt.Equal(staleFetchAt) {
		t.Fatalf("cached payload must retain old fetch time: %+v, %v", cached, err)
	}
	f.assertCurrent("failed", explicit, obsolete, otherKey)
	historical, err := f.repo.GetOperation(ctx, failed)
	if err != nil || historical.State != "failed" {
		t.Fatalf("historical failed operation: %+v, %v", historical, err)
	}

	f.setConfig("rotated-config")
	f.assertCurrent("failed", failed, latestFailure, explicit, obsolete, otherKey)
}
