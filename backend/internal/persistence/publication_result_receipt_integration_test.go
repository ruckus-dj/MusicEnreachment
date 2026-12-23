//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestReadScanPipelinePublicationResultPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
	first := preparePublicationResultFixtureFromExecution(t, publicationExecutionFixture{db: f.db, guard: f.guard}, "")
	second := preparePublicationResultFixtureWithDatabase(t, f.db, "second")
	explicitRetry := preparePublicationResultFixtureWithDatabase(t, f.db, "explicit-retry")
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?),(?,?),(?,?)`,
		f.parent, first.guard.OperationID, f.parent, second.guard.OperationID, f.parent, explicitRetry.guard.OperationID)
	read := func(attempt int) *time.Time {
		t.Helper()
		var got *time.Time
		err := f.db.RunInTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
			var err error
			got, err = readScanPipelinePublicationResultTx(ctx, tx, f.scan, attempt)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	check := func(attempt int, want *time.Time) {
		t.Helper()
		got := read(attempt)
		if (want == nil) != (got == nil) || want != nil && !got.Equal(*want) {
			t.Fatalf("scan attempt %d result = %v; want %v", attempt, got, want)
		}
	}
	commit := func(f publicationExecutionFixture) time.Time {
		t.Helper()
		repo := NewSetupManagerRepository(f.db)
		if ok, err := repo.CommitPublicationResult(t.Context(), f.guard, publicationResultForFixture(f)); err != nil || !ok {
			t.Fatalf("settle generation = %t, %v", ok, err)
		}
		return requirePublicationResultReceipt(t, f.db, f.guard)
	}

	// A historical success without a receipt is unknown, even when linked.
	legacy := uuid.New()
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,finished_at)
		SELECT ?,kind,'succeeded','succeeded',input_snapshot,1,clock_timestamp() FROM operation WHERE id=?`,
		legacy, first.guard.OperationID)
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, legacy)
	check(1, nil)

	firstAt := commit(first)
	check(1, &firstAt)
	check(2, nil)
	secondAt := commit(second)
	check(1, &secondAt)

	// Exact receipt on an unrelated operation cannot match via position or epoch,
	// even when that position has a reconciliation obligation in the lineage.
	unrelated := uuid.New()
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,finished_at)
		SELECT ?,kind,'succeeded','succeeded',input_snapshot,1,clock_timestamp() FROM operation WHERE id=?`,
		unrelated, second.guard.OperationID)
	f.exec(`INSERT INTO publication_result_receipt
		(operation_id,application_attempt,position_id,output_epoch,generation,recorded_at)
		VALUES (?,?,?,?,?,?::timestamptz+interval '1 hour')`,
		unrelated, 1, second.guard.ExpectedPositionID, second.guard.Epoch, uuid.New(), secondAt)
	f.exec(`INSERT INTO scan_pipeline_publication_request(parent_operation_id,output_epoch,position_id,generation,settled_at)
		VALUES (?,?,?,?,clock_timestamp())`, f.parent, second.guard.Epoch, second.guard.ExpectedPositionID, 1)
	check(1, &secondAt)

	// A preserved end keeps explicit retries outside automatic lineage, even
	// when resuming an exact native permit with the same application attempt.
	f.exec(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at) VALUES (?,'failed',clock_timestamp())`,
		explicitRetry.guard.OperationID)
	commit(explicitRetry)
	check(1, &secondAt)

	// A successor operation's new attempt cannot borrow an older receipt.
	f.exec(`UPDATE operation SET attempt=attempt+1 WHERE id=?`, second.guard.OperationID)
	check(1, &firstAt)
	// Retain the scan itself while expiring its completed deliveries.
	cutoff := time.Now().Add(-time.Hour)
	f.exec("UPDATE operation SET finished_at=? WHERE id IN (?, ?, ?)", cutoff.Add(-time.Minute), first.guard.OperationID, second.guard.OperationID, explicitRetry.guard.OperationID)
	repo := NewSetupManagerRepository(f.db)
	if err := repo.DeleteSucceededBefore(t.Context(), cutoff); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ReadOperationCompletionReceipt(t.Context(), first.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetOperation(t.Context(), second.guard.OperationID); err != nil {
		t.Fatalf("mismatched attempt lost its live witness: %v", err)
	}
	check(1, &firstAt)
}

func requirePublicationResultReceipt(t *testing.T, db *bun.DB, guard PublicationDeliveryGuard) time.Time {
	t.Helper()
	var count, order int64
	var recordedAt time.Time
	if err := db.NewRaw(`SELECT count(*) OVER (),recorded_at,receipt_order FROM publication_result_receipt
		WHERE operation_id=? AND application_attempt=? AND position_id=? AND output_epoch=? AND generation=?`,
		guard.OperationID, guard.ApplicationAttempt, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration).
		Scan(t.Context(), &count, &recordedAt, &order); err != nil || count != 1 || order <= 0 || recordedAt.IsZero() {
		t.Fatalf("generation receipt = count %d, time %v, order %d, error %v", count, recordedAt, order, err)
	}
	return recordedAt
}

func requireNoPublicationResultReceipt(t *testing.T, db *bun.DB) {
	t.Helper()
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM publication_result_receipt`).Scan(t.Context(), &count); err != nil || count != 0 {
		t.Fatalf("unexpected generation receipts: count %d, error %v", count, err)
	}
}
