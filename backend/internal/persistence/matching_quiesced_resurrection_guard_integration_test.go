//go:build integration

package persistence_test

import (
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestQuiescedMatchingRunCannotResurrectThroughFallbackOrRetryPostgreSQL(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, true)
	client := openScanEnqueueRiver(t, f.db)
	op, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil || op == nil || op.RiverJobID == nil {
		t.Fatalf("read current fallback wake: operation=%+v err=%v", op, err)
	}
	var candidate persistence.MatchingRuntimeRecoveryCandidateForTest
	candidate.RunID, candidate.Attempt, candidate.CurrentJob = f.runID, op.Attempt, op.RiverJobID
	if err := f.db.NewRaw(`SELECT revision,current_phase FROM matching_acquisition WHERE run_id=?`,
		f.runID).Scan(f.ctx, &candidate.Revision, &candidate.Phase); err != nil {
		t.Fatal(err)
	}
	if candidate.Phase != persistence.MatchingAcquisitionCurrentFallbackWait {
		t.Fatalf("fixture is not a current fallback wait: %+v", candidate)
	}
	if owned, err := f.repository.IsMatchingRuntimeScannerOwnedOperation(f.ctx, f.runID); err != nil || !owned {
		t.Fatalf("current fallback wake is not owned by matching recovery: owned=%v err=%v", owned, err)
	}

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.NewRaw(query, args...).Exec(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Capture a terminal delivery before quiescing. Then exercise both the
	// outer scanner and the transaction's independent guard on that candidate.
	exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, *candidate.CurrentJob)
	exec(`UPDATE matching_run SET quiesced_at=transaction_timestamp() WHERE id=?`, f.runID)
	beforeRecovery := readQuiescedMatchingGraph(t, f)
	if err := f.repository.RecoverMatchingRuntime(f.ctx, client); err != nil {
		t.Fatalf("recover matching runtime: %v", err)
	}
	if err := f.repository.RecoverCurrentFallbackDeliveryForTest(f.ctx, client, candidate); err != nil {
		t.Fatalf("recover captured candidate: %v", err)
	}
	if after := readQuiescedMatchingGraph(t, f); !reflect.DeepEqual(after, beforeRecovery) {
		t.Fatalf("recovery mutated quiesced matching graph: before=%+v after=%+v", beforeRecovery, after)
	}

	// Simulate the original wake being redelivered. The current route recognizes
	// it but must not claim it or change the execution fence.
	exec(`UPDATE river_job SET state='running',finalized_at=NULL,attempt=1 WHERE id=?`, *candidate.CurrentJob)
	beforeClaim := readQuiescedMatchingGraph(t, f)
	if handled, claim, err := f.repository.ClaimCurrentFallbackWake(f.ctx, f.runID, *candidate.CurrentJob, 1); err != nil || !handled || claim != nil {
		t.Fatalf("claim quiesced fallback wake: handled=%v claim=%+v err=%v", handled, claim, err)
	}
	if after := readQuiescedMatchingGraph(t, f); !reflect.DeepEqual(after, beforeClaim) {
		t.Fatalf("claim mutated quiesced matching graph: before=%+v after=%+v", beforeClaim, after)
	}

	exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, *candidate.CurrentJob)
	exec(`UPDATE operation SET state='failed',safe_error='fixture failure',finished_at=now() WHERE id=?`, f.runID)
	exec(`UPDATE matching_run SET state='failed' WHERE id=?`, f.runID)
	beforeRetry := readQuiescedMatchingGraph(t, f)
	if _, err := f.repository.RetryMatchingEvaluationOperationAndEnqueue(f.ctx, f.runID, client,
		persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil); err == nil {
		t.Fatal("retry accepted a quiesced matching run")
	}
	if after := readQuiescedMatchingGraph(t, f); !reflect.DeepEqual(after, beforeRetry) {
		t.Fatalf("retry mutated quiesced matching graph: before=%+v after=%+v", beforeRetry, after)
	}
}

type quiescedMatchingGraphSnapshot struct {
	OperationState  string `bun:"operation_state"`
	OperationStage  string `bun:"operation_stage"`
	RunState        string `bun:"run_state"`
	Phase           string `bun:"current_phase"`
	Revision        int64  `bun:"revision"`
	ExecutionEpoch  int64  `bun:"execution_epoch"`
	CurrentJob      *int64 `bun:"current_river_job_id"`
	CurrentJobState string `bun:"current_job_state"`
	ActiveJob       *int64 `bun:"active_river_job_id"`
	ActiveEpoch     *int64 `bun:"active_execution_epoch"`
	Quiesced        bool   `bun:"is_quiesced"`
	Jobs            int    `bun:"jobs"`
	Deliveries      int    `bun:"deliveries"`
	Registrations   int    `bun:"registrations"`
	Dependencies    int    `bun:"dependencies"`
	Evaluations     int    `bun:"evaluations"`
	ApplyRequests   int    `bun:"apply_requests"`
}

func readQuiescedMatchingGraph(t *testing.T, f fallbackSQLRun) quiescedMatchingGraphSnapshot {
	t.Helper()
	var state quiescedMatchingGraphSnapshot
	if err := f.db.NewRaw(`SELECT
		operation.state AS operation_state,operation.stage AS operation_stage,run.state AS run_state,
		acquisition.current_phase,acquisition.revision,run.execution_epoch,run.current_river_job_id,
		COALESCE((SELECT state::text FROM river_job WHERE id=run.current_river_job_id),'missing') AS current_job_state,
		run.active_river_job_id,run.active_execution_epoch,(run.quiesced_at IS NOT NULL) AS is_quiesced,
		(SELECT count(*) FROM river_job WHERE args->>'operation_id'=run.id::text OR args->>'operation_id' IN (
			SELECT request_id::text FROM matching_fallback_request_registration WHERE run_id=run.id)) AS jobs,
		(SELECT count(*) FROM matching_delivery WHERE run_id=run.id) AS deliveries,
		(SELECT count(*) FROM matching_fallback_request_registration WHERE run_id=run.id) AS registrations,
		(SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=run.id) AS dependencies,
		(SELECT count(*) FROM incoming_match_evaluation WHERE target_run_id=run.id) AS evaluations,
		(SELECT count(*) FROM matching_apply_request WHERE parent_run_id=run.id) AS apply_requests
		FROM matching_run run JOIN operation ON operation.id=run.operation_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id WHERE run.id=?`,
		f.runID).Scan(f.ctx, &state); err != nil {
		t.Fatalf("read quiesced matching graph: %v", err)
	}
	return state
}
