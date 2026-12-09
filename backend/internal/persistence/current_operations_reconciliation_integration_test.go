//go:build integration

package persistence

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCurrentOperationsFollowPublicationReconciliationDependency(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewSetupManagerRepository(db)
	fixture := newPublicationExecutionFixtureWithDatabase(t, db, "")
	position, epoch := fixture.guard.ExpectedPositionID, fixture.guard.Epoch
	blocker := fixture.guard.OperationID
	scheduledAt := time.Date(2026, 12, 8, 12, 15, 0, 0, time.UTC)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE operation SET state='running',stage='preparing' WHERE id=?`, blocker)
	exec(`UPDATE river_job SET state='retryable',scheduled_at=? WHERE id=?`, scheduledAt, fixture.guard.RiverJobID)

	inserter := new(reconciliationDeliveryInserter)
	reconciliationDeliveryRequest(t, repo, ctx, epoch, position, []string{"scope"})
	if changed, err := repo.DispatchPublicationReconciliationPosition(ctx, epoch, position, inserter); err != nil || !changed {
		t.Fatalf("dispatch changed=%v err=%v", changed, err)
	}
	waiting, job := inserter.args[0].OperationID, inserter.ids[0]
	exec(`UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, job)
	guard, claim, err := repo.ClaimPublicationReconciliationDelivery(ctx, waiting, job, 1)
	if err != nil || claim != PublicationReconciliationClaimed {
		t.Fatalf("claim=%s err=%v", claim, err)
	}
	if parked, err := repo.ParkPublicationReconciliationBusyAttempt(ctx, guard, 1, PublicationReconciliationBusyAttemptReason); err != nil || !parked {
		t.Fatalf("parked=%v err=%v", parked, err)
	}

	read := func() CurrentOperationRow {
		t.Helper()
		rows, _, err := repo.ListCurrentOperations(ctx, CurrentOperationsFilter{Kind: "publication", Status: "failed"})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.ID == waiting {
				if row.State != "failed" || row.Stage != "waiting" || row.TargetRef == nil ||
					row.TargetRef.PositionID == nil || *row.TargetRef.PositionID != position {
					t.Fatalf("parked reconciliation changed or lost its target: %+v", row)
				}
				return row
			}
		}
		t.Fatal("parked reconciliation missing")
		return CurrentOperationRow{}
	}
	if got := read().ReconciliationDependency; got == nil || got.Kind != "blocking_publication" ||
		got.OperationID != blocker || got.State != "running" || got.Stage != "preparing" ||
		got.RetryScheduledAt == nil || !got.RetryScheduledAt.Equal(scheduledAt) {
		t.Fatalf("retrying blocker: %+v", got)
	}

	// Settlement is not inferred from a failed operation or a newer event
	// while the exact track attempt is still retained.
	reconciliationDeliveryRequest(t, repo, ctx, epoch, position, []string{"scope"})
	exec(`UPDATE operation SET state='failed',stage='failed',safe_error='Safe publication failure',finished_at=now() WHERE id=?`, blocker)
	if got := read().ReconciliationDependency; got == nil || got.Kind != "blocking_publication" ||
		got.OperationID != blocker || got.State != "failed" || got.SafeError == nil || *got.SafeError != "Safe publication failure" ||
		got.RetryScheduledAt != nil {
		t.Fatalf("failed retained blocker: %+v", got)
	}

	exec(`DELETE FROM track_publication_attempt WHERE operation_id=?`, blocker)
	var successor uuid.UUID
	if err := db.NewRaw(`SELECT operation_id FROM publication_reconciliation_event WHERE output_epoch=? AND position_id=? AND state='pending'`,
		epoch, position).Scan(ctx, &successor); err != nil {
		t.Fatal(err)
	}
	if got := read().ReconciliationDependency; got == nil || got.Kind != "successor" ||
		got.OperationID != successor || got.State != "queued" || got.RetryScheduledAt != nil {
		t.Fatalf("newer reconciliation: %+v", got)
	}
	if changed, err := repo.DispatchPublicationReconciliationPosition(ctx, epoch, position, inserter); err != nil || !changed {
		t.Fatalf("successor dispatched=%v err=%v", changed, err)
	}
	nextJob := inserter.ids[1]
	exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, nextJob)
	if changed, err := repo.RecoverTerminalPublicationReconciliationJob(ctx, nextJob, inserter); err != nil || !changed {
		t.Fatalf("successor terminal=%v err=%v", changed, err)
	}
	if got := read().ReconciliationDependency; got == nil || got.Kind != "successor" ||
		got.OperationID != successor || got.State != "failed" || got.SafeError == nil {
		t.Fatalf("failed newer reconciliation: %+v", got)
	}
}
