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
	rows, total, _, err := f.repo.ListCurrentOperationsWithIssueCount(f.t.Context(), persistence.CurrentOperationsFilter{Status: status})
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
	const kind, key = "provider_artist_search", "artist-search:0:10:example"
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

	var jobID int64
	started := f.now
	if err := f.db.NewRaw(`INSERT INTO river_job
		(kind, queue, args, state, attempt, attempted_at, finalized_at)
		VALUES ('provider_fetch_v1','provider-musicbrainz',jsonb_build_object('operation_id',?::text),
			'discarded',2,?,?) RETURNING id`, child, started, f.now.Add(time.Second)).
		Scan(t.Context(), &jobID); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE operation SET river_job_id=?,provider_execution_epoch=3,mandatory_artist_search=true,
		mandatory_artist_search_attempts=3,mandatory_artist_search_last_charged_epoch=3 WHERE id=?`, jobID, child)
	f.exec(`INSERT INTO operation_delivery_diagnostic
		(operation_id,operation_attempt,river_job_id,river_attempt,river_attempted_at,
		provider_execution_epoch,business_failed,terminal_failure,facts)
		VALUES (?,1,?,2,?,3,true,true,
			'{"delivery_reason":"http_status","delivery_http_status":503,"delivery_stage":"http_request",
			"delivery_action":"password=secret","delivery_role":"provider_response","raw_error":"secret"}')`,
		child, jobID, started)
	checkProjection := func(wantCause, wantDiagnostic bool) {
		t.Helper()
		// A new reader has no worker memory, including after River has pruned
		// the job. The independently failed child is still its own issue.
		rows, total, issues, err := persistence.NewSetupManagerRepository(f.db).
			ListCurrentOperationsWithIssueCount(t.Context(), persistence.CurrentOperationsFilter{Status: "failed"})
		wantTotal := 2
		if !wantCause {
			wantTotal++
		}
		if err != nil || len(rows) != wantTotal || total != wantTotal || issues != wantTotal {
			t.Fatalf("issue rows=%+v total=%d issues=%d err=%v", rows, total, issues, err)
		}
		for _, row := range rows {
			if row.ID != parent {
				if row.ID == independent && (row.ProviderFailure != nil || row.ProviderFailureChild != nil) {
					t.Fatalf("unrelated child has inherited failure: %+v", row)
				}
				continue
			}
			if row.ProviderFailure == nil {
				t.Fatal("attributed edge lost safe text fallback")
			}
			if !wantCause {
				if row.ProviderFailureChild != nil || row.ProviderFailureDiagnostic != nil ||
					row.ProviderFailureReason != nil || row.ProviderFailureHTTPStatus != nil ||
					*row.ProviderFailure != "A required MusicBrainz request failed." {
					t.Fatalf("later failure inherited by older parent: %+v", row)
				}
				return
			}
			ref := row.ProviderFailureChild
			if ref == nil || ref.OperationID != child || ref.OperationAttempt != 1 || *row.ProviderFailure != "provider lookup failed" {
				t.Fatalf("incorrect causal child reference: %+v", row)
			}
			if budget := ref.MandatoryArtistSearch; budget == nil || budget.ReservedAttempts != 3 ||
				budget.MaxAttempts != persistence.MandatoryArtistSearchMaxAttempts {
				t.Fatalf("mandatory search budget missing or confused with delivery attempts: %+v", budget)
			}
			detail := row.ProviderFailureDiagnostic
			if !wantDiagnostic {
				if detail != nil || ref.RiverAttempt != nil || ref.RiverJobID != 0 ||
					row.ProviderFailureReason != nil || row.ProviderFailureHTTPStatus != nil {
					t.Fatalf("stale diagnostic facts survived: %+v", row)
				}
				return
			}
			if detail == nil || detail.Reference == "" || detail.Stage != "http_request" ||
				detail.Action != "" || detail.Role != "provider_response" ||
				ref.RiverJobID != jobID || ref.RiverAttempt == nil || *ref.RiverAttempt != 2 ||
				row.ProviderFailureReason == nil || *row.ProviderFailureReason != "http_status" ||
				row.ProviderFailureHTTPStatus == nil || *row.ProviderFailureHTTPStatus != 503 {
				t.Fatalf("verified diagnostic not projected safely: row=%+v reference=%+v detail=%+v", row, ref, detail)
			}
			return
		}
		t.Fatal("missing parent")
	}
	checkProjection(true, true)
	f.exec(`UPDATE operation_delivery_diagnostic SET provider_execution_epoch=NULL WHERE operation_id=?`, child)
	checkProjection(true, false)
	f.exec(`UPDATE operation_delivery_diagnostic SET provider_execution_epoch=2 WHERE operation_id=?`, child)
	checkProjection(true, false)
	f.exec(`UPDATE operation_delivery_diagnostic SET provider_execution_epoch=3,operation_attempt=2 WHERE operation_id=?`, child)
	checkProjection(true, false)
	f.exec(`UPDATE operation_delivery_diagnostic SET operation_attempt=1 WHERE operation_id=?`, child)
	f.exec(`UPDATE river_job SET queue='maintenance' WHERE id=?`, jobID)
	checkProjection(true, false)
	f.exec(`UPDATE river_job SET queue='provider-musicbrainz',state='completed',attempt=3,attempted_at=? WHERE id=?`,
		parentFinished.Add(time.Second), jobID)
	checkProjection(true, true) // A no-work acknowledgement did not replace the cause.
	f.exec(`DELETE FROM river_job WHERE id=?`, jobID)
	checkProjection(true, true)
	// The same operation ID has a new attempt and exact diagnostic after its
	// old dependency settled, but still before the parent failure.
	laterStarted := f.now.Add(1250 * time.Millisecond)
	laterFinished := f.now.Add(1500 * time.Millisecond)
	var laterJobID int64
	if err := f.db.NewRaw(`INSERT INTO river_job
		(kind, queue, args, state, attempt, attempted_at, finalized_at)
		VALUES ('provider_fetch_v1','provider-musicbrainz',jsonb_build_object('operation_id',?::text),
			'discarded',1,?,?) RETURNING id`, child, laterStarted, laterFinished).
		Scan(t.Context(), &laterJobID); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE operation SET attempt=2,river_job_id=?,provider_execution_epoch=4,finished_at=?,
		safe_error='new failure text' WHERE id=?`, laterJobID, laterFinished, child)
	f.exec(`UPDATE operation_delivery_diagnostic SET operation_attempt=2,river_job_id=?,river_attempt=1,
		river_attempted_at=?,provider_execution_epoch=4 WHERE operation_id=?`, laterJobID, laterStarted, child)
	checkProjection(false, false)
	f.assertCurrent("failed", parent, child, independent)
	f.exec(`UPDATE operation SET attempt=1,river_job_id=?,provider_execution_epoch=3,finished_at=?,
		safe_error='provider lookup failed' WHERE id=?`, jobID, f.now.Add(time.Second), child)
	f.exec(`UPDATE operation_delivery_diagnostic SET operation_attempt=1,river_job_id=?,river_attempt=2,
		river_attempted_at=?,provider_execution_epoch=3 WHERE operation_id=?`, jobID, started, child)
	checkProjection(true, true)
	f.exec(`UPDATE operation SET finished_at=? WHERE id=?`, parentFinished.Add(time.Second), child)
	checkProjection(false, false)
	f.exec(`UPDATE operation SET finished_at=? WHERE id=?`, f.now.Add(time.Second), child)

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
