//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func seedCompletedOperation(t *testing.T, ctx context.Context, repository *SetupManagerRepository, kind, state string, finishedAt time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	createdAt := finishedAt.Add(-2 * time.Minute)
	if _, err := repository.db.NewRaw(`
		INSERT INTO operation(id, kind, state, stage, input_snapshot, created_at, updated_at, finished_at)
		VALUES (?, ?, ?, 'finished', '{}'::jsonb, ?, ?, ?)`,
		id, kind, state, createdAt, finishedAt, finishedAt).Exec(ctx); err != nil {
		t.Fatalf("seed %s operation: %v", kind, err)
	}
	return id
}

func TestDeleteSucceededWithCompletionReceiptsBeforeIsKindScopedAndAtomicPostgreSQL(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.OpenMigrated(t)
	repository := NewSetupManagerRepository(db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	cutoff := now.Add(-24 * time.Hour)
	expired := now.Add(-48 * time.Hour)

	genreID := seedCompletedOperation(t, ctx, repository, genreCatalogRefreshOperationKind, "succeeded", expired)
	otherID := seedCompletedOperation(t, ctx, repository, "move_tools_root", "succeeded", expired)
	freshGenreID := seedCompletedOperation(t, ctx, repository, genreCatalogRefreshOperationKind, "succeeded", now.Add(-time.Hour))

	deleted, err := repository.DeleteSucceededWithCompletionReceiptsBefore(ctx, cutoff)
	if err != nil {
		t.Fatalf("delete receipted successes: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted operations = %d, want 1", deleted)
	}

	var remaining int
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id = ?`, genreID).Scan(ctx, &remaining); err != nil || remaining != 0 {
		t.Fatalf("allowlisted operation count = %d, err = %v", remaining, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id = ?`, otherID).Scan(ctx, &remaining); err != nil || remaining != 1 {
		t.Fatalf("non-allowlisted operation count = %d, err = %v", remaining, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id = ?`, freshGenreID).Scan(ctx, &remaining); err != nil || remaining != 1 {
		t.Fatalf("recent operation count = %d, err = %v", remaining, err)
	}

	receipt, err := repository.ReadOperationCompletionReceipt(ctx, genreID)
	if err != nil {
		t.Fatalf("read completion receipt: %v", err)
	}
	if receipt.Kind != genreCatalogRefreshOperationKind || receipt.Stage != "finished" ||
		!receipt.CreatedAt.Equal(expired.Add(-2*time.Minute)) || !receipt.UpdatedAt.Equal(expired) ||
		!receipt.FinishedAt.Equal(expired) {
		t.Fatalf("completion receipt = %+v", receipt)
	}
	var receipts int
	if err := db.NewRaw(`SELECT count(*) FROM operation_completion_receipt`).Scan(ctx, &receipts); err != nil || receipts != 1 {
		t.Fatalf("receipt count = %d, err = %v", receipts, err)
	}
	if _, err := repository.ReadOperationCompletionReceipt(ctx, freshGenreID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("recent operation receipt error = %v, want no rows", err)
	}
	// Worker and retry reads stay live-only: only the REST receipt fallback can
	// still answer for the deleted operation.
	if _, err := repository.GetOperation(ctx, genreID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted operation read error = %v, want no rows", err)
	}
}

func TestDeleteSucceededWithCompletionReceiptsBeforeKeepsOperationWithoutReceiptOnRestrictPostgreSQL(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.OpenMigrated(t)
	repository := NewSetupManagerRepository(db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	cutoff := now.Add(-24 * time.Hour)
	expired := now.Add(-48 * time.Hour)

	operationID := seedCompletedOperation(t, ctx, repository, genreCatalogRefreshOperationKind, "succeeded", expired)
	if _, err := db.NewRaw(`
		INSERT INTO tools_execution_claim(operation_id, attempt, river_job_id, borrower, borrowed)
		VALUES (?, 1, 1, 'install', true)`, operationID).Exec(ctx); err != nil {
		t.Fatalf("seed dependent claim: %v", err)
	}

	if _, err := repository.DeleteSucceededWithCompletionReceiptsBefore(ctx, cutoff); err == nil {
		t.Fatal("delete with a dependent row unexpectedly succeeded")
	}
	var operations, receipts int
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id = ?`, operationID).Scan(ctx, &operations); err != nil || operations != 1 {
		t.Fatalf("operation count after failed delete = %d, err = %v", operations, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM operation_completion_receipt WHERE operation_id = ?`, operationID).Scan(ctx, &receipts); err != nil || receipts != 0 {
		t.Fatalf("receipt count after failed delete = %d, err = %v", receipts, err)
	}
}
