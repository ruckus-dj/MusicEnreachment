//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

func TestMatchingRuntimeRecoversOnlyCurrentTerminalWakePostgreSQL(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, false)
	client := openScanEnqueueRiver(t, f.db)
	parent, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil || parent == nil || parent.RiverJobID == nil {
		t.Fatalf("read current fallback wake: operation=%+v err=%v", parent, err)
	}
	currentJob := *parent.RiverJobID
	var otherJob int64
	if err := f.db.RunInTx(f.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		inserted, err := client.InsertTx(ctx, tx.Tx, persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil)
		if err != nil {
			return err
		}
		otherJob = inserted.Job.ID
		if _, err := tx.NewRaw(`INSERT INTO matching_delivery (run_id,river_job_id,operation_attempt) VALUES (?,?,?)`,
			f.runID, otherJob, parent.Attempt).Exec(ctx); err != nil {
			return err
		}
		_, err = tx.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, otherJob).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	recover := func(jobID int64) {
		t.Helper()
		if err := f.repository.RecoverMatchingRuntimeForTerminalJob(f.ctx, client, jobID); err != nil {
			t.Fatal(err)
		}
	}
	before := readQuiescedMatchingGraph(t, f)
	recover(currentJob)
	recover(otherJob)
	if after := readQuiescedMatchingGraph(t, f); !reflect.DeepEqual(after, before) {
		t.Fatalf("available current wake or unrelated terminal wake changed matching: before=%+v after=%+v", before, after)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, currentJob).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	recover(otherJob)
	if got := readQuiescedMatchingGraph(t, f); got.OperationState != before.OperationState {
		t.Fatalf("other wake settled current terminal delivery: %+v", got)
	}
	recover(currentJob)
	failed := readQuiescedMatchingGraph(t, f)
	if failed.OperationState != "failed" || failed.RunState != "failed" || failed.Evaluations != 0 || failed.ApplyRequests != 0 {
		t.Fatalf("current terminal wake did not settle without materialization: %+v", failed)
	}
	recover(currentJob)
	if after := readQuiescedMatchingGraph(t, f); !reflect.DeepEqual(after, failed) {
		t.Fatalf("replayed terminal event changed matching: before=%+v after=%+v", failed, after)
	}
}

func TestMatchingRuntimeRecoversEarlyLostDeliveryAtomicallyPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	client := openScanEnqueueRiver(t, f.db)
	before, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil || before.RiverJobID == nil {
		t.Fatalf("read early evaluation: %+v %v", before, err)
	}
	jobID := *before.RiverJobID
	if _, err := f.db.ExecContext(f.ctx, `DELETE FROM river_job WHERE id=?`, jobID); err != nil {
		t.Fatal(err)
	}
	// A scanner may already be inspecting the undelivered job when history
	// expires. Cleanup on another connection must leave its authority intact.
	if err := f.db.RunInTx(f.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var attempt int
		if err := tx.NewRaw(`SELECT op.attempt FROM operation op JOIN matching_run run ON run.operation_id=op.id
			JOIN matching_delivery delivery ON delivery.run_id=run.id
			WHERE run.id=? AND delivery.river_job_id=? AND delivery.consumed_at IS NULL
			FOR UPDATE OF op, run, delivery`, f.runID, jobID).Scan(ctx, &attempt); err != nil {
			return err
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return f.repository.DeleteSucceededBefore(cleanupCtx, time.Now().Add(time.Hour))
	}); err != nil {
		t.Fatalf("cleanup during recovery: %v", err)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(f.ctx, failResumeAfterInsert{client}, jobID); !errors.Is(err, errResumeInsert) {
		t.Fatalf("expected recovery to roll back after an injected River insert failure: %v", err)
	}
	var oldConsumed bool
	var currentJobID int64
	var replacements int
	assertDelivery := func(wantConsumed bool, wantReplacements int) {
		t.Helper()
		if err := f.db.NewRaw(`SELECT delivery.consumed_at IS NOT NULL, op.river_job_id,
			(SELECT count(*) FROM river_job WHERE kind='matching_evaluation_v1' AND args->>'operation_id'=?)
			FROM matching_delivery delivery JOIN operation op ON op.id=delivery.run_id
			WHERE delivery.run_id=? AND delivery.river_job_id=?`, f.runID.String(), f.runID, jobID).
			Scan(f.ctx, &oldConsumed, &currentJobID, &replacements); err != nil {
			t.Fatal(err)
		}
		if oldConsumed != wantConsumed || replacements != wantReplacements {
			t.Fatalf("delivery consumed=%v current=%d replacements=%d", oldConsumed, currentJobID, replacements)
		}
	}
	assertDelivery(false, 0)
	if currentJobID != jobID {
		t.Fatal("failed replacement changed operation")
	}
	for range 2 {
		if err := f.repository.RecoverMatchingRuntimeForTerminalJob(f.ctx, client, jobID); err != nil {
			t.Fatal(err)
		}
	}
	assertDelivery(true, 1)
	if currentJobID == jobID {
		t.Fatal("recovery kept deleted job ID")
	}
	after, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Attempt != before.Attempt || !reflect.DeepEqual(after.InputSnapshot, before.InputSnapshot) {
		t.Fatal("recovery changed the admitted attempt or intent")
	}
	recoveryArgs := fmt.Sprintf(`{"operation_id":%q,"recovery_version":%d}`, f.runID, policy.RecoveryPlanVersion)
	setTerminalDelivery := func(queue, args string) {
		t.Helper()
		if _, err := f.db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now(),queue=?,args=?::jsonb WHERE id=?`,
			queue, args, currentJobID).Exec(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, invalid := range []struct {
		name, queue, args string
	}{
		{name: "wrong queue", queue: persistence.MatchingLocalQueue, args: recoveryArgs},
		{name: "wrong version", queue: persistence.MusicBrainzFetchQueue,
			args: fmt.Sprintf(`{"operation_id":%q,"recovery_version":%d}`, f.runID, policy.RecoveryPlanVersion+1)},
		{name: "wrong operation", queue: persistence.MusicBrainzFetchQueue,
			args: fmt.Sprintf(`{"operation_id":"00000000-0000-0000-0000-000000000000","recovery_version":%d}`, policy.RecoveryPlanVersion)},
		{name: "extra args", queue: persistence.MusicBrainzFetchQueue,
			args: fmt.Sprintf(`{"operation_id":%q,"recovery_version":%d,"extra":true}`, f.runID, policy.RecoveryPlanVersion)},
	} {
		setTerminalDelivery(invalid.queue, invalid.args)
		if err := f.repository.RecoverMatchingRuntimeForTerminalJob(f.ctx, client, currentJobID); err != nil {
			t.Fatal(err)
		}
		unchanged, err := f.repository.GetOperation(f.ctx, f.runID)
		if err != nil || !reflect.DeepEqual(unchanged, after) {
			t.Fatalf("%s changed the operation: %+v %v", invalid.name, unchanged, err)
		}
	}
	setTerminalDelivery(persistence.MusicBrainzFetchQueue, recoveryArgs)
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(f.ctx, client, currentJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(f.ctx, `DELETE FROM river_job WHERE id=?`, currentJobID); err != nil {
		t.Fatal(err)
	}
	retried, err := f.repository.RetryMatchingEvaluationOperationAndEnqueue(f.ctx, f.runID, client,
		persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil)
	if err != nil || retried == nil || retried.RiverJobID == nil || *retried.RiverJobID == currentJobID ||
		retried.Attempt != before.Attempt+1 || !reflect.DeepEqual(retried.InputSnapshot, before.InputSnapshot) {
		t.Fatalf("explicit retry did not replace the pruned job without changing its intent: %+v %v", retried, err)
	}

	// A terminal Artist browse still has a River row and an attempt-scoped probe.
	currentJobID = *retried.RiverJobID
	setTerminalDelivery(persistence.MusicBrainzFetchQueue, fmt.Sprintf(`{"operation_id":%q}`, f.runID))
	if _, err := f.db.NewRaw(`UPDATE matching_acquisition SET current_phase=? WHERE run_id=?;
		UPDATE operation SET stage='artist_recording_browse' WHERE id=?;
		UPDATE matching_delivery SET recording_probe_mbid=run_id,registered_at=now()-interval '1 day'
		WHERE run_id=? AND river_job_id=?`, persistence.MatchingAcquisitionReleaseHydration,
		f.runID, f.runID, f.runID, currentJobID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(f.ctx, client, currentJobID); err != nil {
		t.Fatal(err)
	}
	next, err := f.repository.RetryMatchingEvaluationOperationAndEnqueue(f.ctx, f.runID, client,
		persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil)
	if err != nil || next == nil || next.RiverJobID == nil || next.Attempt != retried.Attempt+1 {
		t.Fatalf("retry terminal browse: %+v %v", next, err)
	}
	var fresh bool
	if err := f.db.NewRaw(`SELECT prior.operation_attempt=? AND prior.consumed_at IS NOT NULL AND prior.recording_probe_mbid=prior.run_id
		AND d.operation_attempt=? AND d.consumed_at IS NULL AND d.recording_probe_mbid IS NULL
		AND d.registered_at>prior.registered_at AND j.queue=?
		FROM matching_delivery prior JOIN matching_delivery d ON d.run_id=prior.run_id
		JOIN river_job j ON j.id=d.river_job_id
		WHERE prior.run_id=? AND prior.river_job_id=? AND d.river_job_id=?`,
		retried.Attempt, next.Attempt, persistence.MatchingLocalQueue, f.runID, currentJobID, *next.RiverJobID).Scan(f.ctx, &fresh); err != nil || !fresh {
		t.Fatalf("browse retry did not preserve the old registration and start locally: fresh=%v err=%v", fresh, err)
	}
}
