//go:build integration

package service_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestOperationsKeepsPositiveTerminalSnapshotAfterPhysicalSuccessDeletionPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	database := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(database)
	operationID := uuid.New()
	finishedAt := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
	if _, err := database.NewRaw(`
		INSERT INTO operation(id, kind, state, stage, input_snapshot, created_at, updated_at, finished_at)
		VALUES (?, 'refresh_genre_catalog_v1', 'succeeded', 'finished', '{}'::jsonb, ?, ?, ?)`,
		operationID, finishedAt.Add(-2*time.Minute), finishedAt, finishedAt).Exec(ctx); err != nil {
		t.Fatalf("seed completed operation: %v", err)
	}
	if err := repository.DeleteSucceededBefore(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatalf("cleanup succeeded operations: %v", err)
	}

	operations := service.NewOperations(repository)
	snapshot, err := operations.Snapshot(ctx, operationID)
	if err != nil {
		t.Fatalf("snapshot deleted success: %v", err)
	}
	if snapshot.ID != operationID || snapshot.Kind != "refresh_genre_catalog_v1" ||
		snapshot.State != "succeeded" || snapshot.Stage != "finished" ||
		snapshot.FinishedAt == nil || !snapshot.FinishedAt.Equal(finishedAt) {
		t.Fatalf("terminal snapshot = %+v", snapshot)
	}
	detail, err := operations.Detail(ctx, operationID)
	if err != nil {
		t.Fatalf("detail deleted success: %v", err)
	}
	if detail.Snapshot.State != "succeeded" || len(detail.CleanupResults) != 0 {
		t.Fatalf("terminal detail = %+v", detail)
	}
	// Worker and retry reads remain live-only.
	if _, err := operations.Get(ctx, operationID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("worker read error = %v, want no rows", err)
	}
	if _, err := operations.Retry(ctx, operationID); err == nil {
		t.Fatal("retry unexpectedly resolved a physically deleted operation")
	}
}
