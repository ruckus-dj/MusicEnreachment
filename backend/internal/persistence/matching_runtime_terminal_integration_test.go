//go:build integration

package persistence_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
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
