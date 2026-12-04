//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

func TestMatchingRuntimeRecoversSeparateTerminalWakePostgreSQL(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, false)
	ctx := f.ctx
	client := openScanEnqueueRiver(t, f.db)
	parent, err := f.repository.GetOperation(ctx, f.runID)
	if err != nil || parent.RiverJobID == nil {
		t.Fatalf("read parent: %+v, %v", parent, err)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *parent.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	claim, outcome, err := f.repository.ClaimMatchingDelivery(ctx, f.runID, parent.Attempt, *parent.RiverJobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim parent: %v, %v", outcome, err)
	}
	changed, err := f.repository.CompleteEmptyFallbackPlanForDelivery(ctx, client, f.runID, parent.Attempt, *parent.RiverJobID, claim, 0)
	if err != nil || !changed {
		t.Fatalf("park fallback: %v, %v", changed, err)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, *parent.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var wakeID int64
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		result, err := client.InsertTx(ctx, tx.Tx, persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil)
		if err != nil {
			return err
		}
		wakeID = result.Job.ID
		_, err = tx.NewRaw(`INSERT INTO matching_delivery (run_id,river_job_id,operation_attempt) VALUES (?,?,?)`, f.runID, wakeID, parent.Attempt).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before := fallbackWakeContractState(t, f.runID, ctx, f.db)
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, wakeID); err != nil {
		t.Fatal(err)
	}
	if got := fallbackWakeContractState(t, f.runID, ctx, f.db); got != before {
		t.Fatalf("available wake must not recover: before=%+v after=%+v", before, got)
	}
	var unrelatedID int64
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		result, err := client.InsertTx(ctx, tx.Tx, persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil)
		if err != nil {
			return err
		}
		unrelatedID = result.Job.ID
		_, err = tx.NewRaw(`UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, unrelatedID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, unrelatedID); err != nil {
		t.Fatal(err)
	}
	before = fallbackWakeContractState(t, f.runID, ctx, f.db)
	if before.Phase == persistence.MatchingAcquisitionFallbackEvaluationSealed || before.HandoffCount != 0 {
		t.Fatalf("unregistered terminal wake must not recover: %+v", before)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, wakeID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	// Even a terminal wake is not permission to seal while a dependency is
	// still outstanding. Remove this synthetic dependency before exercising the
	// real empty-plan continuation.
	var dependencyID string
	if err := f.db.NewRaw(`SELECT id FROM operation WHERE kind='scan_source' LIMIT 1`).Scan(ctx, &dependencyID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO matching_provider_dependency (parent_run_id,request_id,cache_key) VALUES (?,?,'pending-test')`, f.runID, dependencyID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, wakeID); err != nil {
		t.Fatal(err)
	}
	if got := fallbackWakeContractState(t, f.runID, ctx, f.db); got != before {
		t.Fatalf("pending dependency must block recovery: before=%+v after=%+v", before, got)
	}
	if _, err := f.db.NewRaw(`DELETE FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=?`, f.runID, dependencyID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, wakeID); err != nil {
		t.Fatal(err)
	}
	sealed := fallbackWakeContractState(t, f.runID, ctx, f.db)
	if sealed.Phase != persistence.MatchingAcquisitionFallbackEvaluationSealed || sealed.HandoffCount != 1 || sealed.WakeCount != before.WakeCount+1 {
		t.Fatalf("terminal separate wake did not continue fallback: before=%+v after=%+v", before, sealed)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, wakeID); err != nil {
		t.Fatal(err)
	}
	if got := fallbackWakeContractState(t, f.runID, ctx, f.db); got != sealed {
		t.Fatalf("duplicate terminal wake changed accepted fallback: before=%+v after=%+v", sealed, got)
	}
	current, err := f.repository.GetOperation(ctx, f.runID)
	if err != nil || current.RiverJobID == nil {
		t.Fatalf("read sealed wake: %+v, %v", current, err)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *current.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	oldClaim, outcome, err := f.repository.ClaimMatchingDelivery(ctx, f.runID, current.Attempt, *current.RiverJobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim sealed wake: %v, %v", outcome, err)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, *current.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE matching_delivery SET consumed_at=now() WHERE run_id=? AND river_job_id=?`, f.runID, *current.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	failedRetry := sealedWakeRetryFailure{RiverInserter: client, retrier: client, err: errors.New("injected retry failure")}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, failedRetry, wakeID); !errors.Is(err, failedRetry.err) {
		t.Fatalf("expected transactional retry failure, got %v", err)
	}
	var jobState string
	if err := f.db.NewRaw(`SELECT state FROM river_job WHERE id=?`, *current.RiverJobID).Scan(ctx, &jobState); err != nil || jobState != "cancelled" {
		t.Fatalf("failed recovery did not roll back River: %q, %v", jobState, err)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, wakeID); err != nil {
		t.Fatal(err)
	}
	recovered, err := f.repository.GetOperation(ctx, f.runID)
	if err != nil || recovered.RiverJobID == nil || *recovered.RiverJobID != *current.RiverJobID || recovered.Attempt != current.Attempt {
		t.Fatalf("separate terminal wake did not recover sealed current delivery: %+v, %v", recovered, err)
	}
	if err := f.db.NewRaw(`SELECT state FROM river_job WHERE id=?`, *current.RiverJobID).Scan(ctx, &jobState); err != nil || jobState != "available" {
		t.Fatalf("sealed delivery was not rearmed: %q, %v", jobState, err)
	}
	var resetFence bool
	if err := f.db.NewRaw(`SELECT run.execution_epoch=? AND run.active_execution_epoch IS NULL
			AND run.active_river_job_id IS NULL AND run.active_river_attempt IS NULL AND delivery.consumed_at IS NULL
		FROM matching_run run JOIN matching_delivery delivery ON delivery.run_id=run.id
		WHERE run.id=? AND delivery.river_job_id=?`, oldClaim.ExecutionEpoch+1, f.runID, *current.RiverJobID).Scan(ctx, &resetFence); err != nil || !resetFence {
		t.Fatalf("sealed wake did not advance and release its exact execution fence: %v, %v", resetFence, err)
	}
	if got := fallbackWakeContractState(t, f.runID, ctx, f.db); got.HandoffCount != sealed.HandoffCount || got.WakeCount != sealed.WakeCount {
		t.Fatalf("sealed wake recovery replaced the handoff or delivery: before=%+v after=%+v", sealed, got)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, wakeID); err != nil {
		t.Fatal(err)
	}
	again, err := f.repository.GetOperation(ctx, f.runID)
	if err != nil || again.RiverJobID == nil || *again.RiverJobID != *recovered.RiverJobID {
		t.Fatalf("duplicate notification replaced live recovery: %+v, %v", again, err)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=2 WHERE id=?`, *current.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	newClaim, outcome, err := f.repository.ClaimMatchingDelivery(ctx, f.runID, current.Attempt, *current.RiverJobID, 2)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed || newClaim.ExecutionEpoch <= oldClaim.ExecutionEpoch {
		t.Fatalf("rearmed River attempt could not claim a fresh execution: %+v, %v, %v", newClaim, outcome, err)
	}
	if stillCurrent, err := f.repository.IsMatchingDeliveryCurrent(ctx, f.runID, current.Attempt, *current.RiverJobID, oldClaim); err != nil || stillCurrent {
		t.Fatalf("old execution revived under the new River attempt: %v, %v", stillCurrent, err)
	}
}

type sealedWakeRetryFailure struct {
	persistence.RiverInserter
	retrier persistence.RiverRetrier
	err     error
}

func (failure sealedWakeRetryFailure) JobRetryTx(ctx context.Context, tx *sql.Tx, id int64) (*rivertype.JobRow, error) {
	if _, err := failure.retrier.JobRetryTx(ctx, tx, id); err != nil {
		return nil, err
	}
	return nil, failure.err
}
