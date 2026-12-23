//go:build integration

package persistence_test

import (
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestCurrentOperationsSeparateMatchingWaitFromClaimedExecution(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(f.ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(status, display string, total int) {
		t.Helper()
		rows, count, _, err := f.repository.ListCurrentOperationsWithIssueCount(f.ctx, persistence.CurrentOperationsFilter{
			Kind: "matching", Status: status,
		})
		if err != nil || len(rows) != total || count != total {
			t.Fatalf("%s filter: rows=%v total=%d want=%d err=%v", status, rows, count, total, err)
		}
		if total == 1 && (rows[0].ID != f.runID || rows[0].DisplayState != display) {
			t.Fatalf("%s filter: row=%+v want display=%s", status, rows[0], display)
		}
	}

	exec(`UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, f.jobID)
	expect("running", "", 0)
	expect("queued", "queued", 1)
	claim, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim outcome=%v err=%v", outcome, err)
	}
	expect("running", "running", 1)
	if consumed, err := f.repository.ConsumePendingMatchingDelivery(f.ctx, f.runID, 1, f.jobID, claim); err != nil || !consumed {
		t.Fatalf("park pending matching: consumed=%v err=%v", consumed, err)
	}
	exec(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, f.jobID)
	expect("queued", "waiting_dependency", 1)
	expect("running", "", 0)
	expect("attention", "", 0)

	// A lookalike job, even with exact arguments, does not own this run.
	var staleJob int64
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,args,state,attempt)
		VALUES ('matching_evaluation_v1',jsonb_build_object('operation_id',?::text),'running',1) RETURNING id`,
		f.runID).Scan(f.ctx, &staleJob); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,2)`, f.runID, staleJob)
	expect("running", "", 0)
	expect("queued", "waiting_dependency", 1)

	// A registered current-attempt wake may become eligible before Claim
	// updates operation.river_job_id. It is not running until that claim.
	var wake int64
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,args,state)
		VALUES ('matching_evaluation_v1',jsonb_build_object('operation_id',?::text),'available') RETURNING id`,
		f.runID).Scan(f.ctx, &wake); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,1)`, f.runID, wake)
	expect("queued", "queued", 1)
	exec(`UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, wake)
	expect("running", "", 0)
	if _, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, wake, 1); err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim wake outcome=%v err=%v", outcome, err)
	}
	expect("running", "running", 1)
	exec(`UPDATE river_job SET state='retryable', metadata=jsonb_build_object('output',jsonb_build_object(
		'delivery_attempted_at', attempted_at, 'delivery_attempt', attempt, 'delivery_reason', 'dependency_pending',
		'delivery_action', 'reconcile_matching', 'delivery_stage', 'matching')) WHERE id=?`, wake)
	expect("queued", "waiting_retry", 1)
	expect("running", "", 0)
	var started time.Time
	if err := f.db.NewRaw(`SELECT attempted_at FROM river_job WHERE id=?`, wake).Scan(f.ctx, &started); err != nil {
		t.Fatal(err)
	}
	stamp := deliverydiagnostic.ExecutionStamp{JobID: wake, Attempt: 1, AttemptedAt: started}
	retryRows, _, _, err := f.repository.ListCurrentOperationsWithIssueCount(f.ctx, persistence.CurrentOperationsFilter{Kind: "matching", Status: "queued"})
	if err != nil || len(retryRows) != 1 {
		t.Fatalf("read matching retry: rows=%+v err=%v", retryRows, err)
	}
	row := retryRows[0]
	if row.DeliveryReason == nil || *row.DeliveryReason != "dependency_pending" ||
		row.DeliveryDiagnostic == nil || row.DeliveryDiagnostic.Reference != stamp.Reference() ||
		row.DeliveryDiagnostic.Action != deliverydiagnostic.ActionReconcileMatching ||
		row.DeliveryDiagnostic.Stage != deliverydiagnostic.StageMatching {
		t.Fatalf("registered matching retry lost its own evidence: %+v", row)
	}
	exec(`UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=?`, wake)
	retryRows, _, _, err = f.repository.ListCurrentOperationsWithIssueCount(f.ctx, persistence.CurrentOperationsFilter{Kind: "matching", Status: "queued"})
	if err != nil || len(retryRows) != 1 || retryRows[0].DisplayState != "waiting_retry" ||
		retryRows[0].DeliveryReason != nil || retryRows[0].DeliveryDiagnostic != nil {
		t.Fatalf("stale matching evidence changed the retry display: rows=%+v err=%v", retryRows, err)
	}
}
