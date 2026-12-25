//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestMandatoryArtistSearchStartupRejectsConcurrentEdgeSettlement(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	run.exec(t, `DELETE FROM river_job WHERE id=?`, run.fence.RiverJobID)
	hook := &mandatoryBudgetWriteHook{db: run.db, fence: run.fence, match: "UPDATE OPERATION SET RIVER_JOB_ID=",
		authority: `UPDATE matching_provider_dependency SET terminal_outcome='failed',settled_at=now()
			WHERE request_id=? RETURNING parent_run_id::text`}
	repo := persistence.NewSetupManagerRepository(run.db.WithQueryHook(hook))
	err := repo.RecoverMandatoryMatchingProviderDeliveries(run.ctx, run.client)
	if !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) || hook.hits != 1 || hook.err != nil {
		t.Fatalf("recovery=%v hits=%d writer=%v", err, hook.hits, hook.err)
	}
	assertMandatoryArtistSearchRecovery(t, run, "running", "failed", 0, 0)
}

func TestMandatoryArtistSearchParentChangeRollsBackWake(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	hook := &mandatoryBudgetWriteHook{db: run.db, fence: run.fence, match: "UPDATE MATCHING_PROVIDER_DEPENDENCY SET TERMINAL_OUTCOME=",
		authority: `UPDATE operation SET attempt=attempt+1 WHERE id=(
			SELECT parent_run_id FROM matching_provider_dependency WHERE request_id=?) RETURNING id::text`}
	repo := persistence.NewSetupManagerRepository(run.db.WithQueryHook(hook))
	changed, err := repo.FailMandatoryArtistSearchDelivery(run.ctx, run.fence, run.client, deliverydiagnostic.Outcome{}, func(op *persistence.Operation) error {
		message, now := "The required artist search failed.", time.Now().UTC()
		op.State, op.Stage, op.SafeError, op.FinishedAt = "failed", "provider_fetch_failed", &message, &now
		return nil
	})
	if changed || err == nil || hook.hits != 1 || hook.err != nil {
		t.Fatalf("changed=%t err=%v hits=%d writer=%v", changed, err, hook.hits, hook.err)
	}
	assertMandatoryArtistSearchRecovery(t, run, "running", "", 0, 1)
}

func TestMandatoryArtistSearchStartupReplacesOnlyMissingDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	fence := run.fence
	retryAt := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)
	run.exec(t, `UPDATE operation SET mandatory_artist_search_attempts=1,
		mandatory_artist_search_last_charged_epoch=?, mandatory_artist_search_retry_at=? WHERE id=?`,
		fence.ExecutionEpoch, retryAt, fence.OperationID)
	run.exec(t, `DELETE FROM river_job WHERE id=?`, fence.RiverJobID)

	for i := 0; i < 2; i++ {
		if err := run.repository.RecoverMandatoryMatchingProviderDeliveries(run.ctx, run.client); err != nil {
			t.Fatal(err)
		}
	}
	var jobID, epoch int64
	var attempt, count int
	var deadline, scheduledAt time.Time
	var available, claimCleared bool
	if err := run.db.NewRaw(`SELECT operation.river_job_id, operation.provider_execution_epoch,
		operation.attempt, operation.mandatory_artist_search_attempts, operation.mandatory_artist_search_retry_at,
		job.scheduled_at, job.state='scheduled' AND job.queue=? AND job.kind='provider_fetch_v1'
			AND job.args=jsonb_build_object('operation_id',operation.id::text),
		operation.provider_delivery_claimed_at IS NULL
		FROM operation JOIN river_job job ON job.id=operation.river_job_id WHERE operation.id=?`,
		persistence.MusicBrainzFetchQueue, fence.OperationID).
		Scan(run.ctx, &jobID, &epoch, &attempt, &count, &deadline, &scheduledAt, &available, &claimCleared); err != nil {
		t.Fatal(err)
	}
	if jobID == fence.RiverJobID || epoch != fence.ExecutionEpoch+1 || attempt != fence.Attempt || count != 1 ||
		!deadline.Equal(retryAt) || !scheduledAt.Equal(retryAt) || !available || !claimCleared {
		t.Fatalf("replacement job %d: epoch=%d attempt=%d count=%d retry=%v scheduled=%v exact=%v released=%v",
			jobID, epoch, attempt, count, deadline, scheduledAt, available, claimCleared)
	}
	if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(run.ctx, fence); !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
		t.Fatalf("old delivery can still reserve: %v", err)
	}
	if _, claimed, err := run.repository.ClaimProviderOperationDelivery(run.ctx, fence.OperationID, fence.Attempt, fence.RiverJobID); err != nil || claimed {
		t.Fatalf("old job claimed replacement: %v, %v", claimed, err)
	}
	assertMandatoryArtistSearchRecovery(t, run, "running", "", 0, 1)
}

func TestMandatoryArtistSearchStartupDoesNotReplaceExhaustedOrStaleDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	for _, name := range []string{"exhausted", "changed configuration", "superseded target"} {
		t.Run(name, func(t *testing.T) {
			run := next(t)
			switch name {
			case "exhausted":
				run.exec(t, `UPDATE operation SET mandatory_artist_search_attempts=?,
					mandatory_artist_search_last_charged_epoch=? WHERE id=?`,
					persistence.MandatoryArtistSearchMaxAttempts, run.fence.ExecutionEpoch, run.fence.OperationID)
			case "changed configuration":
				run.exec(t, `UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, uuid.NewString())
			case "superseded target":
				run.exec(t, `UPDATE incoming_matching_generation SET high_water=high_water+1 WHERE current_run_id=?`, run.admission.OriginalRunID)
			}
			run.exec(t, `DELETE FROM river_job WHERE id=?`, run.fence.RiverJobID)
			if err := run.repository.RecoverMandatoryMatchingProviderDeliveries(run.ctx, run.client); err != nil {
				t.Fatal(err)
			}
			wantWakes := 0
			if name == "exhausted" {
				wantWakes = 1
			}
			assertMandatoryArtistSearchRecovery(t, run, "failed", "failed", wantWakes, 0)
			if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(run.ctx, run.fence); !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
				t.Fatalf("terminal job can still send: %v", err)
			}
		})
	}
}

func TestMandatoryArtistSearchRecoverySettlesAcceptedEmptyResponsePostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	for _, name := range []string{"completed", "cancelled", "discarded", "runtime missing", "startup missing"} {
		t.Run(name, func(t *testing.T) {
			run := next(t)
			payload := captureMandatoryEmptySearchForRecovery(t, run, persistence.MandatoryArtistSearchMaxAttempts)
			// A later epoch may have started before the job disappeared. The
			// receipt is owned by the application attempt, not the epoch.
			run.exec(t, `UPDATE operation SET provider_execution_epoch=provider_execution_epoch+1 WHERE id=?`, run.fence.OperationID)
			jobID := run.fence.RiverJobID
			wantJobs := 1
			if name == "startup missing" || name == "runtime missing" {
				run.exec(t, `DELETE FROM river_job WHERE id=?`, jobID)
				wantJobs = 0
			} else {
				run.exec(t, `UPDATE river_job SET state=?::river_job_state, finalized_at=now() WHERE id=?`, name, jobID)
			}
			run.repository.SetRiverInserter(run.client)
			if name == "startup missing" {
				if err := run.repository.RecoverMandatoryMatchingProviderDeliveries(run.ctx, run.client); err != nil {
					t.Fatal(err)
				}
			} else {
				if name == "completed" {
					injected := errors.New("injected accepted response wake failure")
					run.repository.SetRiverInserter(mandatoryArtistSearchWakeFailure{RiverInserter: run.client, err: injected})
					if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, &jobID); !errors.Is(err, injected) || len(ids) != 0 {
						t.Fatalf("failed receipt recovery reported IDs = %v, %v", ids, err)
					}
					assertMandatoryArtistSearchRecovery(t, run, "running", "", 0, wantJobs)
					run.repository.SetRiverInserter(run.client)
				}
				if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, &jobID); err != nil || len(ids) != 1 || ids[0] != run.fence.OperationID {
					t.Fatalf("settled IDs = %v, %v", ids, err)
				}
			}
			if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, nil); err != nil || len(ids) != 0 {
				t.Fatalf("duplicate recovery settled IDs = %v, %v", ids, err)
			}
			receipt, err := run.repository.GetMatchingArtistResponse(run.ctx, run.admission.OriginalRunID, run.fence.OperationID)
			if err != nil || receipt == nil || !sameJSON(receipt.Payload, payload) {
				t.Fatalf("settled receipt = %+v, %v", receipt, err)
			}
			assertMandatoryArtistSearchRecovery(t, run, "succeeded", "succeeded", 1, wantJobs)
		})
	}
}

func TestMandatoryArtistSearchRuntimeMissingDoesNotReplayEarlierAttemptPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	jobID := run.fence.RiverJobID
	// A receipt from application attempt 1 must not settle attempt 2. Unlike
	// startup recovery, runtime recovery does not replace a missing delivery.
	captureMandatoryEmptySearchForRecovery(t, run, 1)
	run.exec(t, `UPDATE operation SET attempt=2, provider_execution_epoch=provider_execution_epoch+1,
		mandatory_artist_search_attempts=0, mandatory_artist_search_last_charged_epoch=NULL WHERE id=?`, run.fence.OperationID)
	run.exec(t, `DELETE FROM river_job WHERE id=?`, jobID)
	run.repository.SetRiverInserter(run.client)
	if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, &jobID); err != nil || len(ids) != 1 || ids[0] != run.fence.OperationID {
		t.Fatalf("settled IDs = %v, %v", ids, err)
	}
	assertMandatoryArtistSearchRecovery(t, run, "failed", "failed", 1, 0)
}

func TestMandatoryArtistSearchTerminalRequiresExactRiverRowPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	jobID := run.fence.RiverJobID
	run.exec(t, `UPDATE river_job SET state='cancelled', finalized_at=now() WHERE id=?`, jobID)
	run.repository.SetRiverInserter(run.client)
	for _, test := range []struct {
		name, mutation string
	}{
		{"kind", `UPDATE river_job SET kind='operation_v1' WHERE id=?`},
		{"queue", `UPDATE river_job SET queue='default' WHERE id=?`},
		{"extra argument", `UPDATE river_job SET args=args || '{"discography":false}' WHERE id=?`},
		{"foreign operation", `UPDATE river_job SET args='{"operation_id":"00000000-0000-0000-0000-000000000001"}' WHERE id=?`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Cleanup(func() {
				run.exec(t, `UPDATE river_job SET kind='provider_fetch_v1',queue=?,
					args=jsonb_build_object('operation_id',?::text) WHERE id=?`,
					persistence.MusicBrainzFetchQueue, run.fence.OperationID, jobID)
			})
			run.exec(t, test.mutation, jobID)
			if err := run.repository.RecoverMandatoryMatchingProviderDeliveries(run.ctx, run.client); err != nil {
				t.Fatal(err)
			}
			for _, target := range []*int64{&jobID, nil} {
				if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, target); err != nil || len(ids) != 0 {
					t.Fatalf("foreign job settled IDs = %v, %v", ids, err)
				}
			}
			assertMandatoryArtistSearchRecovery(t, run, "running", "", 0, 0)
			var registeredJob int64
			if err := run.db.NewRaw(`SELECT river_job_id FROM operation WHERE id=?`, run.fence.OperationID).
				Scan(run.ctx, &registeredJob); err != nil || registeredJob != jobID {
				t.Fatalf("foreign job treated as missing: %d, %v", registeredJob, err)
			}
		})
	}
}

func TestMandatoryArtistSearchTerminalWakeRollbackPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	jobID := run.fence.RiverJobID
	run.exec(t, `UPDATE river_job SET state='cancelled', finalized_at=now() WHERE id=?`, jobID)
	injected := errors.New("injected wake insertion failure")
	run.repository.SetRiverInserter(mandatoryArtistSearchWakeFailure{RiverInserter: run.client, err: injected})
	if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, &jobID); !errors.Is(err, injected) || len(ids) != 0 {
		t.Fatalf("failed recovery reported IDs = %v, %v", ids, err)
	}
	assertMandatoryArtistSearchRecovery(t, run, "running", "", 0, 1)

	artistID := uuid.NewString()
	key := "artist-lookup:" + artistID
	lookup := &persistence.Operation{
		ID: uuid.New(), Kind: "provider_artist_lookup", State: "queued", Stage: "queued", Attempt: 1,
		InputSnapshot:                 json.RawMessage(`{"schema_version":1,"mbid":"` + artistID + `"}`),
		ProviderSourceID:              run.operation.ProviderSourceID,
		ProviderConfigurationIdentity: run.operation.ProviderConfigurationIdentity,
		ProviderCacheKey:              &key,
	}
	if err := run.repository.CreateOperationAndEnqueue(run.ctx, lookup, run.client,
		service.ProviderFetchOperationArgs{OperationID: lookup.ID}, nil); err != nil {
		t.Fatal(err)
	}
	run.exec(t, `UPDATE river_job SET state='cancelled', finalized_at=now() WHERE id=?`, *lookup.RiverJobID)
	if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, nil); !errors.Is(err, injected) || len(ids) != 1 || ids[0] != lookup.ID {
		t.Fatalf("mandatory wake failure interfered with lookup recovery: IDs = %v, %v", ids, err)
	}
	assertMandatoryArtistSearchRecovery(t, run, "running", "", 0, 1)

	run.repository.SetRiverInserter(run.client)
	if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, nil); err != nil || len(ids) != 1 || ids[0] != run.fence.OperationID {
		t.Fatalf("replayed recovery settled IDs = %v, %v", ids, err)
	}
	if ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, &jobID); err != nil || len(ids) != 0 {
		t.Fatalf("duplicate recovery settled IDs = %v, %v", ids, err)
	}
	assertMandatoryArtistSearchRecovery(t, run, "failed", "failed", 1, 1)
}

func TestMandatoryArtistSearchFailureSettlesOnlyFrozenDependencyPostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	for _, delivery := range []string{"live", "generic live", "cancelled", "missing"} {
		for _, authority := range []string{"current", "stale", "mismatched key"} {
			// A refused live failure below already exercises cancellation
			// and both recovery passes for each non-current authority.
			if delivery == "cancelled" && authority != "current" {
				continue
			}
			t.Run(delivery+"/"+authority, func(t *testing.T) {
				run := next(t)
				fence := run.fence
				otherRun := uuid.New()
				run.exec(t, `INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt)
					VALUES (?,'matching_evaluation_v1','queued','waiting_provider','{}',1)`, otherRun)
				run.exec(t, `INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
					grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state,fence_version)
					SELECT ?,?,?,plan_digest,immutable_plan,grouping_revision,grouping_epoch,provider_source_id,
						provider_configuration_identity,'queued',fence_version FROM matching_run WHERE id=?`,
					otherRun, otherRun, otherRun.String(), run.admission.OriginalRunID)
				run.exec(t, `INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`,
					otherRun, fence.OperationID, *run.operation.ProviderCacheKey)
				wantOutcome, wantWakes := "failed", 1
				switch authority {
				case "stale":
					run.exec(t, `UPDATE incoming_matching_generation SET high_water=high_water+1 WHERE current_run_id=?`, run.admission.OriginalRunID)
					wantWakes = 0
				case "mismatched key":
					run.exec(t, `UPDATE matching_provider_dependency SET cache_key='artist-search:0:10:Other Artist'
						WHERE parent_run_id=? AND request_id=?`, run.admission.OriginalRunID, fence.OperationID)
					wantOutcome, wantWakes = "", 0
				}
				jobs, recoverTerminal := 1, true
				transition := func(op *persistence.Operation) error {
					message, now := "The required artist search failed.", time.Now().UTC()
					op.State, op.Stage, op.SafeError, op.FinishedAt = "failed", "provider_fetch_failed", &message, &now
					return nil
				}
				switch delivery {
				case "live":
					changed, err := run.repository.FailMandatoryArtistSearchDelivery(run.ctx, fence, run.client,
						deliverydiagnostic.Outcome{}, transition)
					if authority == "current" {
						if err != nil || !changed {
							t.Fatalf("owned live failure = %v, %v", changed, err)
						}
						recoverTerminal = false
					} else {
						if !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) || changed {
							t.Fatalf("stale live failure = %v, %v", changed, err)
						}
						assertMandatoryArtistSearchRecovery(t, run, "running", "", 0, jobs)
						run.exec(t, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, fence.RiverJobID)
					}
				case "generic live":
					changed, err := run.repository.FailProviderOperationForDelivery(run.ctx, fence, run.client,
						deliverydiagnostic.Outcome{}, transition)
					if err != nil || !changed {
						t.Fatalf("generic live failure = %v, %v", changed, err)
					}
					recoverTerminal = false
				case "cancelled":
					run.exec(t, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, fence.RiverJobID)
				case "missing":
					run.exec(t, `DELETE FROM river_job WHERE id=?`, fence.RiverJobID)
					jobs = 0
				}
				run.repository.SetRiverInserter(run.client)
				for i := 0; i < 2; i++ {
					ids, err := run.repository.RecoverTerminalMusicBrainzTTL(run.ctx, &fence.RiverJobID)
					wantChange := i == 0 && recoverTerminal
					if err != nil || (wantChange && (len(ids) != 1 || ids[0] != fence.OperationID)) || (!wantChange && len(ids) != 0) {
						t.Fatalf("recovery %d = %v, %v", i, ids, err)
					}
				}
				assertMandatoryArtistSearchRecovery(t, run, "failed", wantOutcome, wantWakes, jobs)
				var pending bool
				var foreignWakes int
				if err := run.db.NewRaw(`SELECT terminal_outcome IS NULL AND settled_at IS NULL,
					(SELECT count(*) FROM river_job WHERE kind='matching_evaluation_v1'
						AND args=jsonb_build_object('operation_id',?::text))
					FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=?`,
					otherRun.String(), otherRun, fence.OperationID).Scan(run.ctx, &pending, &foreignWakes); err != nil || !pending || foreignWakes != 0 {
					t.Fatalf("unrelated edge pending=%v, wakes=%d, err=%v", pending, foreignWakes, err)
				}
			})
		}
	}
}

type mandatoryArtistSearchWakeFailure struct {
	persistence.RiverInserter
	err error
}

func (inserter mandatoryArtistSearchWakeFailure) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	inserted, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	if _, isWake := args.(persistence.MatchingEvaluationWakeArgs); err == nil && isWake {
		return nil, inserter.err
	}
	return inserted, err
}

func captureMandatoryEmptySearchForRecovery(t *testing.T, run pendingAutomaticArtistDelivery, count int) json.RawMessage {
	t.Helper()
	run.exec(t, `UPDATE operation SET mandatory_artist_search_attempts=?,
		mandatory_artist_search_last_charged_epoch=? WHERE id=?`, count, run.fence.ExecutionEpoch, run.fence.OperationID)
	payload := json.RawMessage(`{"created":"2026-01-02T03:04:05Z","count":0,"offset":0,"artists":[]}`)
	if err := run.cache.ApplySuccessfulDiscovery(run.ctx, persistence.ProviderSuccessfulResponse{
		Ticket: persistence.ProviderRefreshTicket{
			ProviderSourceID: *run.operation.ProviderSourceID, ProviderID: *run.operation.ProviderID,
			CacheKey: *run.operation.ProviderCacheKey, ConfigurationIdentity: *run.operation.ProviderConfigurationIdentity,
		},
		FetchedAt: time.Now().UTC(), Payload: payload, Delivery: &run.fence,
	}); err != nil {
		t.Fatalf("capture accepted empty response: %v", err)
	}
	return payload
}

func assertMandatoryArtistSearchRecovery(t *testing.T, run pendingAutomaticArtistDelivery, wantState, wantOutcome string, wantWakes, wantJobs int) {
	t.Helper()
	var state, stage, outcome string
	var wakes, registeredWakes, jobs int
	if err := run.db.NewRaw(`SELECT operation.state, operation.stage, COALESCE(dependency.terminal_outcome,''),
		(SELECT count(*) FROM river_job WHERE kind='matching_evaluation_v1'
			AND args=jsonb_build_object('operation_id',dependency.parent_run_id::text) AND id<>?),
		(SELECT count(*) FROM matching_delivery WHERE run_id=dependency.parent_run_id AND river_job_id<>?),
		(SELECT count(*) FROM river_job WHERE queue=? AND kind='provider_fetch_v1'
			AND args=jsonb_build_object('operation_id',operation.id::text))
		FROM operation JOIN matching_provider_dependency dependency ON dependency.request_id=operation.id
		WHERE operation.id=? AND dependency.parent_run_id=?`,
		run.jobID, run.jobID, persistence.MusicBrainzFetchQueue, run.fence.OperationID, run.admission.OriginalRunID).
		Scan(run.ctx, &state, &stage, &outcome, &wakes, &registeredWakes, &jobs); err != nil {
		t.Fatal(err)
	}
	if state != wantState || outcome != wantOutcome || wakes != wantWakes || registeredWakes != wantWakes || jobs != wantJobs ||
		stage == persistence.MusicBrainzUnavailableStage {
		t.Fatalf("recovery state/stage/outcome=%s/%s/%s wakes=%d/%d exact provider jobs=%d; want %s/%s, %d wakes, %d jobs",
			state, stage, outcome, wakes, registeredWakes, jobs, wantState, wantOutcome, wantWakes, wantJobs)
	}
}
