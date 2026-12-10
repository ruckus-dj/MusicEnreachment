//go:build integration

package persistence

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCurrentOperationsHideRetiredPublicationReconciliation(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewSetupManagerRepository(db)
	fixture := newPublicationExecutionFixtureWithDatabase(t, db, "")
	position, epoch := fixture.guard.ExpectedPositionID, fixture.guard.Epoch
	blocker, retired := fixture.guard.OperationID, uuid.New()
	if _, err := db.ExecContext(ctx, `UPDATE operation SET state='failed',stage='failed',
		safe_error='Safe publication failure',finished_at=now() WHERE id=?`, blocker); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,safe_error,input_snapshot,finished_at)
		VALUES (?,'publication_reconcile_v1','failed','waiting',?,
			jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text),now())`,
		retired, PublicationReconciliationBusyAttemptReason, position, epoch); err != nil {
		t.Fatal(err)
	}

	rows, _, err := repo.ListCurrentOperations(ctx, CurrentOperationsFilter{Kind: "publication", Status: "failed"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != blocker {
		t.Fatalf("current publication failures = %+v, want only %v", rows, blocker)
	}
	history, err := repo.GetOperation(ctx, retired)
	if err != nil || history == nil || history.Stage != "waiting" {
		t.Fatalf("retired operation history = %+v, %v", history, err)
	}
}
