package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type completionReceiptOperationsRepository struct {
	*memoryOperations
	getErr  error
	receipt *persistence.OperationCompletionReceipt
}

func (repository *completionReceiptOperationsRepository) GetOperation(ctx context.Context, id uuid.UUID) (*persistence.Operation, error) {
	if repository.getErr != nil {
		return nil, repository.getErr
	}
	return repository.memoryOperations.GetOperation(ctx, id)
}

func (repository *completionReceiptOperationsRepository) ReadOperationCompletionReceipt(_ context.Context, id uuid.UUID) (*persistence.OperationCompletionReceipt, error) {
	if repository.receipt == nil || repository.receipt.OperationID != id {
		return nil, fmt.Errorf("read operation completion receipt: %w", sql.ErrNoRows)
	}
	return repository.receipt, nil
}

func (repository *completionReceiptOperationsRepository) ReadOperationWithCleanupItems(context.Context, uuid.UUID) (*persistence.OperationWithCleanupItems, error) {
	return nil, fmt.Errorf("read operation cleanup detail: read operation: %w", sql.ErrNoRows)
}

func TestOperationSnapshotFallsBackToCompletionReceipt(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	createdAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	updatedAt := createdAt.Add(2 * time.Minute)
	finishedAt := updatedAt
	repository := &completionReceiptOperationsRepository{
		memoryOperations: &memoryOperations{values: map[uuid.UUID]*persistence.Operation{}},
		getErr:           fmt.Errorf("get operation: %w", sql.ErrNoRows),
		receipt: &persistence.OperationCompletionReceipt{
			OperationID: id, Kind: "refresh_genre_catalog_v1", Stage: "finished",
			CreatedAt: createdAt, UpdatedAt: updatedAt, FinishedAt: finishedAt,
		},
	}

	snapshot, err := NewOperations(repository).Snapshot(ctx, id)
	if err != nil {
		t.Fatalf("snapshot deleted operation: %v", err)
	}
	if snapshot.ID != id || snapshot.Kind != "refresh_genre_catalog_v1" ||
		snapshot.State != "succeeded" || snapshot.Stage != "finished" {
		t.Fatalf("receipt snapshot = %+v", snapshot)
	}
	if !snapshot.CreatedAt.Equal(createdAt) || !snapshot.UpdatedAt.Equal(updatedAt) ||
		snapshot.FinishedAt == nil || !snapshot.FinishedAt.Equal(finishedAt) {
		t.Fatalf("receipt timestamps = %+v", snapshot)
	}
	if _, err := NewOperations(repository).Get(ctx, id); err == nil {
		t.Fatal("worker read unexpectedly used the completion receipt")
	}
}

func TestOperationSnapshotPrefersLiveOperationOverReceipt(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	live := &persistence.Operation{ID: id, Kind: "refresh_genre_catalog_v1", State: "running", Stage: "refreshing"}
	repository := &completionReceiptOperationsRepository{
		memoryOperations: &memoryOperations{values: map[uuid.UUID]*persistence.Operation{id: live}},
		receipt: &persistence.OperationCompletionReceipt{
			OperationID: id, Kind: "refresh_genre_catalog_v1", Stage: "finished",
			CreatedAt: time.Now(), UpdatedAt: time.Now(), FinishedAt: time.Now(),
		},
	}

	snapshot, err := NewOperations(repository).Snapshot(ctx, id)
	if err != nil {
		t.Fatalf("snapshot live operation: %v", err)
	}
	if snapshot.State != "running" || snapshot.Stage != "refreshing" {
		t.Fatalf("live snapshot = %+v", snapshot)
	}
}

func TestOperationSnapshotKeepsDatabaseErrors(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	databaseErr := errors.New("database unavailable")
	repository := &completionReceiptOperationsRepository{
		memoryOperations: &memoryOperations{values: map[uuid.UUID]*persistence.Operation{}},
		getErr:           databaseErr,
		receipt: &persistence.OperationCompletionReceipt{
			OperationID: id, Kind: "refresh_genre_catalog_v1", Stage: "finished",
			CreatedAt: time.Now(), UpdatedAt: time.Now(), FinishedAt: time.Now(),
		},
	}

	if _, err := NewOperations(repository).Snapshot(ctx, id); !errors.Is(err, databaseErr) {
		t.Fatalf("snapshot error = %v, want database error", err)
	}
}

func TestOperationSnapshotWithoutReceiptReaderReturnsNotFound(t *testing.T) {
	ctx := context.Background()
	repository := &missingOperationRepository{memoryOperations: &memoryOperations{values: map[uuid.UUID]*persistence.Operation{}}}

	if _, err := NewOperations(repository).Snapshot(ctx, uuid.New()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("snapshot error = %v, want no rows", err)
	}
}

func TestOperationDetailFallsBackToCompletionReceipt(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	finishedAt := time.Date(2026, 12, 1, 10, 2, 0, 0, time.UTC)
	repository := &completionReceiptOperationsRepository{
		memoryOperations: &memoryOperations{values: map[uuid.UUID]*persistence.Operation{}},
		getErr:           fmt.Errorf("get operation: %w", sql.ErrNoRows),
		receipt: &persistence.OperationCompletionReceipt{
			OperationID: id, Kind: "refresh_genre_catalog_v1", Stage: "finished",
			CreatedAt: finishedAt.Add(-2 * time.Minute), UpdatedAt: finishedAt, FinishedAt: finishedAt,
		},
	}

	detail, err := NewOperations(repository).Detail(ctx, id)
	if err != nil {
		t.Fatalf("detail deleted operation: %v", err)
	}
	if detail.Snapshot.ID != id || detail.Snapshot.State != "succeeded" || len(detail.CleanupResults) != 0 {
		t.Fatalf("receipt detail = %+v", detail)
	}
}

type missingOperationRepository struct {
	*memoryOperations
}

func (*missingOperationRepository) GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error) {
	return nil, fmt.Errorf("get operation: %w", sql.ErrNoRows)
}
