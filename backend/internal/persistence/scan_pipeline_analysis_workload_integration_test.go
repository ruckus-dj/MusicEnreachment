//go:build integration

package persistence_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestScanPipelineAnalysisWorkloadUsesExactClaims(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	f := normalizedWorkOperationWithDatabase(t, db, "/srv/workload-analysis", true, []persistence.SourceAnalysisStepInput{
		{Step: persistence.SourceStepSHA256, State: "pending"},
		{Step: persistence.SourceStepMetadata, State: "pending"},
		{Step: persistence.SourceStepProbe, State: "pending"},
		{Step: persistence.SourceStepFingerprint, State: "failed", SafeError: new("test failure")},
	})
	run := finishedWorkloadScan(t, db, f.root)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
		VALUES (?,2,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, run.ID)
	foreignLocation := insertAnalysisLocation(t, ctx, db, f.root.ID, "other/unrelated.flac", 2048, probeMtime())
	foreignWork := normalizedWork(t, ctx, f.repository, f.root, foreignLocation,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"})
	exec(`INSERT INTO scan_pipeline_analysis(scan_operation_id,scan_attempt,work_id,step,outcome,settled_at)
		VALUES (?,2,?,'sha256','failed',CURRENT_TIMESTAMP)`, run.ID, foreignWork.ID)
	exec(`INSERT INTO scan_pipeline_analysis(scan_operation_id,scan_attempt,work_id,step)
		VALUES (?,1,?,'sha256'), (?,1,?,'probe'), (?,1,?,'metadata'), (?,1,?,'probe')`,
		run.ID, f.work.ID, run.ID, f.work.ID, run.ID, f.work.ID, run.ID, uuid.New())
	// A committed failure that is still the exact step's current state.
	exec(`INSERT INTO scan_pipeline_analysis(scan_operation_id,scan_attempt,work_id,step,outcome,settled_at)
		VALUES (?,1,?,'fingerprint','failed',CURRENT_TIMESTAMP)`, run.ID, f.work.ID)
	assertWorkload := func(want persistence.ScanPipelineWorkload) {
		t.Helper()
		snapshot, err := f.repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, run.Attempt)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := snapshot.Workload["analysis"]; !ok || got != want {
			t.Fatalf("analysis workload = %+v (present %t), want %+v", got, ok, want)
		}
	}
	assertWorkload(persistence.ScanPipelineWorkload{Ready: 3, Blocked: 1, Failed: 1})

	op := normalizedOperation(t, f.root, f.location, f.work,
		persistence.SourceAnalysisModeBatch, nil, nil, true, false, nil, true)
	if err := f.admit(t, ctx, op); err != nil {
		t.Fatal(err)
	}
	jobID := *op.RiverJobID
	exec(`UPDATE river_job SET queue=?, state='available', scheduled_at='2000-01-01 00:00:00+00' WHERE id=?`,
		persistence.SourceAnalysisQueue, jobID)
	assertWorkload(persistence.ScanPipelineWorkload{Ready: 2, WaitingDependency: 1, Blocked: 1, Failed: 1})
	exec(`UPDATE river_job SET args=jsonb_build_object('operation_id',?::text) WHERE id=?`, uuid.New(), jobID)
	assertWorkload(persistence.ScanPipelineWorkload{WaitingDependency: 1, Blocked: 3, Failed: 1})
	exec(`UPDATE river_job SET args=jsonb_build_object('operation_id',?::text),
		state='retryable', scheduled_at='2999-01-01 00:00:00+00' WHERE id=?`, op.ID, jobID)
	assertWorkload(persistence.ScanPipelineWorkload{WaitingDependency: 1, Delayed: 2, Blocked: 1, Failed: 1})
	readRetries := func() map[string]persistence.ScanPipelineRetrySummary {
		t.Helper()
		snapshot, err := f.repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, run.Attempt)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot.Retries
	}
	if retries := readRetries(); len(retries) != 0 {
		t.Fatalf("no prior execution: %+v", retries)
	}
	exec(`UPDATE river_job SET attempt=1, attempted_at='2000-01-01 00:00:00+00' WHERE id=?`, jobID)
	retries := readRetries()
	got := retries["analysis"]
	if len(retries) != 1 || got.JobID != jobID || got.Positions != nil || !got.Partial ||
		got.Kind != "analyze_source_v1" || got.OperationID != op.ID || got.RiverAttempt == nil || *got.RiverAttempt != 1 {
		t.Fatalf("exact analysis delivery does not prove which track positions will be affected: %+v", retries)
	}
	exec(`UPDATE river_job SET state='retryable', scheduled_at='2000-01-01 00:00:00+00' WHERE id=?`, jobID)
	assertWorkload(persistence.ScanPipelineWorkload{Ready: 2, WaitingDependency: 1, Blocked: 1, Failed: 1})
	if retries := readRetries(); len(retries) != 0 {
		t.Fatalf("due analysis retry: %+v", retries)
	}

	exec(`UPDATE river_job SET state='running', attempt=1, attempted_at='2000-01-01 00:00:00+00' WHERE id=?`, jobID)
	if _, _, _, err := f.repository.StartNormalizedSourceAnalysisDelivery(ctx, op.ID,
		persistence.SourceAnalysisOperationDelivery{Attempt: op.Attempt, JobID: jobID}, "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repository.ClaimSourceAnalysisStep(ctx, persistence.SourceStepClaim{
		WorkID: f.work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: jobID, Step: persistence.SourceStepSHA256,
	}); err != nil {
		t.Fatal(err)
	}
	assertWorkload(persistence.ScanPipelineWorkload{Active: 1, Ready: 1, WaitingDependency: 1, Blocked: 1, Failed: 1})

	// The same River row may be redelivered. Its new execution does not
	// reactivate a claim persisted by the previous execution.
	exec(`UPDATE operation SET started_at='2000-01-02 00:00:00+00' WHERE id=?`, op.ID)
	exec(`UPDATE source_analysis_step SET updated_at='2000-01-02 00:00:00+00' WHERE work_id=? AND step='sha256'`, f.work.ID)
	exec(`UPDATE river_job SET attempt=2, attempted_at='2000-01-03 00:00:00+00' WHERE id=?`, jobID)
	assertWorkload(persistence.ScanPipelineWorkload{WaitingDependency: 1, Blocked: 3, Failed: 1})

	// Attempt 2 has one old failure and one still unresolved sibling. Only
	// proven retirement may remove the former from both live projections.
	exec(`UPDATE source_analysis_step SET state='failed',safe_error='old failure'
		WHERE work_id=? AND step='sha256'`, foreignWork.ID)
	exec(`UPDATE scan_pipeline_analysis SET safe_error='old failure'
		WHERE scan_operation_id=? AND scan_attempt=2 AND work_id=?`, run.ID, foreignWork.ID)
	exec(`INSERT INTO scan_pipeline_analysis(scan_operation_id,scan_attempt,work_id,step,outcome,settled_at)
		VALUES (?,2,?,'fingerprint','failed',CURRENT_TIMESTAMP)`, run.ID, f.work.ID)
	assertFailures := func(want int) {
		t.Helper()
		snapshot, err := f.repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, 2)
		if err != nil {
			t.Fatal(err)
		}
		current := snapshot.CurrentErrors.Analysis
		if current == nil || *current != want || snapshot.Workload["analysis"] != (persistence.ScanPipelineWorkload{Failed: want}) || snapshot.Status.Failed != 2 {
			t.Fatalf("want %d live and two historical failures: %+v", want, snapshot)
		}
	}
	assertFailures(2)
	exec(`UPDATE source_analysis_work SET invalidated_at=now(),current_location_id=NULL WHERE id=?`, foreignWork.ID)
	if n, err := persistence.NewSetupManagerRepository(db).RetireDetachedSourceAnalysis(ctx, 1); err != nil || n != 1 {
		t.Fatalf("retire historical work: n=%d err=%v", n, err)
	}
	assertFailures(1)
	var preserved bool
	if err := db.NewRaw(`SELECT work_retired AND outcome='failed' AND safe_error='old failure'
		AND settled_at IS NOT NULL AND NOT EXISTS (SELECT FROM source_analysis_step WHERE work_id=link.work_id)
		FROM scan_pipeline_analysis link WHERE scan_operation_id=? AND scan_attempt=2 AND work_id=? AND step='sha256'`,
		run.ID, foreignWork.ID).Scan(ctx, &preserved); err != nil || !preserved {
		t.Fatalf("retirement lost failure receipt: preserved=%v err=%v", preserved, err)
	}
	exec(`UPDATE scan_pipeline_analysis SET work_retired=false
		WHERE scan_operation_id=? AND scan_attempt=2 AND work_id=?`, run.ID, foreignWork.ID)
	unknown, err := f.repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if unknown.CurrentErrors.Analysis != nil || unknown.Workload["analysis"] != (persistence.ScanPipelineWorkload{Failed: 1, Partial: true}) {
		t.Fatalf("missing step without proof was treated as resolved: %+v", unknown)
	}
}

func TestScanPipelineAnalysisWorkloadSeparatesFailedReceiptFromRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	f := normalizedWorkOperationWithDatabase(t, db, "/srv/workload-analysis-retry", true,
		[]persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}})
	run := finishedWorkloadScan(t, db, f.root)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO scan_pipeline_analysis(scan_operation_id,scan_attempt,work_id,step)
		VALUES (?,?,?,'sha256')`, run.ID, run.Attempt, f.work.ID)
	op := f.batchOperation(t)
	if err := f.admit(t, ctx, op); err != nil {
		t.Fatal(err)
	}
	claim := func(op *persistence.Operation, riverAttempt int) int {
		t.Helper()
		jobID := *op.RiverJobID
		exec(`UPDATE river_job SET state='running',finalized_at=NULL,queue=?,attempt=?,
			attempted_at='2000-01-01 00:00:00+00' WHERE id=?`, persistence.SourceAnalysisQueue, riverAttempt, jobID)
		if _, _, _, err := f.repository.StartNormalizedSourceAnalysisDelivery(ctx, op.ID,
			persistence.SourceAnalysisOperationDelivery{Attempt: op.Attempt, JobID: jobID}, "linux", "amd64"); err != nil {
			t.Fatal(err)
		}
		attempt, err := f.repository.ClaimSourceAnalysisStep(ctx, persistence.SourceStepClaim{
			WorkID: f.work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: jobID, Step: persistence.SourceStepSHA256,
		})
		if err != nil {
			t.Fatal(err)
		}
		return attempt
	}
	if err := f.repository.FailSourceAnalysisStep(ctx, persistence.SourceStepFailure{
		WorkID: f.work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID,
		Step: persistence.SourceStepSHA256, StepAttempt: claim(op, 1), SafeError: "test failure",
	}); err != nil {
		t.Fatal(err)
	}
	delivery := persistence.SourceAnalysisOperationDelivery{Attempt: op.Attempt, JobID: *op.RiverJobID}
	if err := f.repository.SettleNormalizedSourceAnalysisDelivery(ctx, op.ID, delivery, "failed", "failed", "test failure"); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE river_job SET state='completed',finalized_at=CURRENT_TIMESTAMP WHERE id=?`, *op.RiverJobID)

	// Re-admit the step independently, leaving the old failed scan receipt
	// attached to the original operation.
	exec(`UPDATE source_analysis_step SET state='pending',safe_error=NULL,last_operation_id=NULL,input_snapshot=NULL
		WHERE work_id=? AND step='sha256'`, f.work.ID)
	unowned := f.batchOperation(t)
	if err := f.admit(t, ctx, unowned); err != nil {
		t.Fatal(err)
	}
	readLedger := func(t *testing.T) sql.NullString {
		t.Helper()
		var raw sql.NullString
		if err := db.NewRaw(`SELECT result::text FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?`,
			run.ID, run.Attempt).Scan(ctx, &raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, state := range []string{"queued", "running"} {
		if state == "running" {
			claim(unowned, 1)
		}
		t.Run("unproven "+state+" retry", func(t *testing.T) {
			check := func(status persistence.ScanPipelineStatus, err error) {
				t.Helper()
				if err != nil || status.CompletionState != persistence.ScanPipelineCompletionUnproven ||
					status.FinishedAt != nil || status.Frozen || status.Failed != 1 || status.ScanFinishedAt == nil {
					t.Fatalf("unproven retry status = %+v, %v", status, err)
				}
			}
			snapshot, err := f.repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, run.Attempt)
			check(snapshot.Status, err)
			if workload, ok := snapshot.Workload["analysis"]; ok {
				t.Fatalf("unowned execution leaked into analysis counts: %+v", workload)
			}
			check(f.repository.ReadScanPipelineStatus(ctx, run.ID, run.Attempt))
			if raw := readLedger(t); raw.Valid {
				t.Fatalf("unproven retry froze result: %s", raw.String)
			}
		})
	}
	// Historical-only ambiguity is different: nothing is executing now.
	if err := f.repository.SettleNormalizedSourceAnalysisDelivery(ctx, unowned.ID,
		persistence.SourceAnalysisOperationDelivery{Attempt: unowned.Attempt, JobID: *unowned.RiverJobID},
		"failed", "failed", "unowned failure"); err != nil {
		t.Fatal(err)
	}
	terminal, err := f.repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, run.Attempt)
	if err != nil || terminal.Status.CompletionState != persistence.ScanPipelineCompletionComplete ||
		terminal.Status.FinishedAt == nil || terminal.Status.Frozen || readLedger(t).Valid {
		t.Fatalf("historical error should not hold the scan open: %+v, %v", terminal.Status, err)
	}
	frozen, err := f.repository.ReadScanPipelineStatus(ctx, run.ID, run.Attempt)
	if err != nil {
		t.Fatal(err)
	}
	frozenBytes := readLedger(t)
	if frozen.FinishedAt == nil || frozen.Failed != 1 || !frozen.Frozen || !frozenBytes.Valid {
		t.Fatalf("expected a frozen scan result with one analysis failure: %+v", frozen)
	}
	exec(`UPDATE source_analysis_step SET last_operation_id=? WHERE work_id=? AND step='sha256'`, op.ID, f.work.ID)
	assertWorkload := func(want persistence.ScanPipelineWorkload, wantCurrentFailures int) {
		t.Helper()
		snapshot, err := f.repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, run.Attempt)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := snapshot.Workload["analysis"]; !ok || got != want {
			t.Fatalf("analysis workload = %+v (present %t), want %+v", got, ok, want)
		}
		if got := snapshot.CurrentErrors.Analysis; got == nil {
			t.Fatalf("current analysis failures are unknown, want %d", wantCurrentFailures)
		} else if *got != wantCurrentFailures {
			t.Fatalf("current analysis failures = %d, want %d", *got, wantCurrentFailures)
		}
		if snapshot.Status.Failed != 1 {
			t.Fatalf("historical analysis failures = %d, want 1", snapshot.Status.Failed)
		}
	}
	assertWorkload(persistence.ScanPipelineWorkload{Failed: 1}, 1)

	// An unrelated operation's later failure is not workload of this attempt,
	// even on the same immutable work/step selected by the display-error overlay.
	exec(`UPDATE source_analysis_step SET last_operation_id=? WHERE work_id=? AND step='sha256'`, uuid.New(), f.work.ID)
	snapshot, err := f.repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, run.Attempt)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := snapshot.Workload["analysis"]; ok {
		t.Fatalf("unattributable analysis workload was reported: %+v", got)
	}

	// Recovery returns the same exact step to pending while preserving its prior owner.
	exec(`UPDATE source_analysis_step SET state='pending',safe_error=NULL,last_operation_id=?
		WHERE work_id=? AND step='sha256'`, op.ID, f.work.ID)
	assertWorkload(persistence.ScanPipelineWorkload{Ready: 1}, 0)
	exec(`UPDATE source_analysis_step SET state='failed',safe_error='test failure'
		WHERE work_id=? AND step='sha256'`, f.work.ID)

	retry := f.batchOperation(t)
	retry.ID, retry.Attempt, retry.RiverJobID = op.ID, op.Attempt, op.RiverJobID
	intent, err := persistence.DecodeSourceAnalysisOperationSnapshot(retry.InputSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	intent.RetryFailedOperationID = &op.ID
	retry.InputSnapshot, err = json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.admit(t, ctx, retry); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE river_job SET scheduled_at='2000-01-01 00:00:00+00' WHERE id=?`, *retry.RiverJobID)
	assertWorkload(persistence.ScanPipelineWorkload{Ready: 1}, 0)
	stepAttempt := claim(retry, 2)
	assertWorkload(persistence.ScanPipelineWorkload{Active: 1}, 0)
	digest := sha256.Sum256([]byte("successful retry"))
	if _, err := f.repository.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{
		WorkID: f.work.ID, OperationID: retry.ID, OperationAttempt: retry.Attempt, JobID: *retry.RiverJobID,
		StepAttempt: stepAttempt, SHA256: digest[:], CalculatedAt: time.Unix(1, 0), Algorithm: "sha256",
	}); err != nil {
		t.Fatal(err)
	}
	assertWorkload(persistence.ScanPipelineWorkload{}, 0)
	if got := readLedger(t); got != frozenBytes {
		t.Fatalf("later retry rewrote frozen result: got %s, want %s", got.String, frozenBytes.String)
	}
}

func TestScanPipelineGroupingWorkloadRequiresExactPendingObligation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, repository, "/srv/workload-grouping")
	run := finishedWorkloadScan(t, db, root)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at,grouping_pending)
		VALUES (?,2,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,true)`, run.ID)
	exec(`INSERT INTO scan_pipeline_folder(scan_operation_id,scan_attempt,root_id,folder,pending)
		VALUES (?,1,?,'a/',true), (?,1,?,'b/',true), (?,1,?,'c/',false), (?,2,?,'a/',true)`,
		run.ID, root.ID, run.ID, root.ID, run.ID, root.ID, run.ID, root.ID)
	assertWorkload := func(want persistence.ScanPipelineWorkload) {
		t.Helper()
		snapshot, err := repository.ReadScanPipelineAttemptSnapshot(ctx, run.ID, run.Attempt)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := snapshot.Workload["grouping"]; !ok || got != want {
			t.Fatalf("grouping workload = %+v (present %t), want %+v", got, ok, want)
		}
	}

	exec(`UPDATE incoming_grouping_state SET needs_refresh=true WHERE singleton`)
	assertWorkload(persistence.ScanPipelineWorkload{})
	exec(`UPDATE scan_pipeline_run SET grouping_pending=true WHERE scan_operation_id=? AND scan_attempt=1`, run.ID)
	assertWorkload(persistence.ScanPipelineWorkload{Ready: 2})
	exec(`UPDATE scan_pipeline_folder SET pending=false WHERE scan_operation_id=? AND scan_attempt=1`, run.ID)
	assertWorkload(persistence.ScanPipelineWorkload{Ready: 1})
	exec(`UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton`)
	assertWorkload(persistence.ScanPipelineWorkload{Blocked: 1})
}

func finishedWorkloadScan(t *testing.T, db *bun.DB, root *persistence.SourceRoot) *persistence.Operation {
	t.Helper()
	ctx := t.Context()
	run := newSourceScanOperation(t, ctx, db, root, "running")
	repository := persistence.NewSourceInventoryRepository(db)
	if err := repository.FinishSourceScanDelivery(ctx, run.ID, run.Attempt, *run.RiverJobID, "succeeded", "finished", ""); err != nil {
		t.Fatal(err)
	}
	return run
}
