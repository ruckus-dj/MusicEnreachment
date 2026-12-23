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
		INSERT INTO operation(id, kind, state, stage, input_snapshot, created_at, updated_at, finished_at, safe_error)
		VALUES (?, ?, ?, 'finished', '{}'::jsonb, ?, ?, ?, CASE WHEN ?='failed' THEN 'synthetic failure' END)`,
		id, kind, state, createdAt, finishedAt, finishedAt, state).Exec(ctx); err != nil {
		t.Fatalf("seed %s operation: %v", kind, err)
	}
	return id
}

func TestDeleteSucceededBeforeReceiptsOnlyDeletedRowsPostgreSQL(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := NewSetupManagerRepository(db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	cutoff := now.Add(-24 * time.Hour)
	expired := now.Add(-48 * time.Hour)

	genreID := seedCompletedOperation(t, ctx, repository, "refresh_genre_catalog_v1", "succeeded", expired)
	otherID := seedCompletedOperation(t, ctx, repository, "move_tools_root", "succeeded", expired)
	freshGenreID := seedCompletedOperation(t, ctx, repository, "refresh_genre_catalog_v1", "succeeded", now.Add(-time.Hour))

	// Enumeration and grouping are done, but the analysis link is not.
	scanID := seedCompletedOperation(t, ctx, repository, "scan_source", "succeeded", expired)
	if _, err := db.ExecContext(ctx, `INSERT INTO scan_pipeline_run
		(scan_operation_id,scan_attempt,started_at,scan_finished_at,grouped_at)
		VALUES (?,1,?,?,?)`, scanID, expired, expired, expired); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO scan_pipeline_analysis
		(scan_operation_id,scan_attempt,work_id,step) VALUES (?,1,?,'probe')`, scanID, uuid.New()); err != nil {
		t.Fatal(err)
	}

	lockedID := seedCompletedOperation(t, ctx, repository, "cleanup_source_analysis_artifacts", "succeeded", expired)
	owner, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Rollback()
	if _, err := owner.ExecContext(ctx, "SELECT id FROM operation WHERE id=? FOR UPDATE", lockedID); err != nil {
		t.Fatal(err)
	}
	// This claim has no FK to operation. Its writer fences registration
	// with the same operation lock as claimCleanupArtifact.
	if _, err := owner.ExecContext(ctx, `INSERT INTO source_analysis_artifact_cleanup_item
		(artifact_id,operation_id,operation_attempt,job_id,relative_output_path,state)
		VALUES (?,?,1,1,'held.flac','claimed')`, uuid.New(), lockedID); err != nil {
		t.Fatal(err)
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := repository.DeleteSucceededBefore(cleanupCtx, cutoff); err != nil {
		t.Fatalf("delete receipted successes: %v", err)
	}
	if _, err := repository.GetOperation(ctx, lockedID); err != nil {
		t.Fatalf("locked operation: %v", err)
	}

	var pending int
	if err := db.NewRaw(`SELECT count(*) FROM scan_pipeline_analysis WHERE scan_operation_id=? AND outcome IS NULL`,
		scanID).Scan(ctx, &pending); err != nil || pending != 1 {
		t.Fatalf("unfinished scan links = %d, err = %v", pending, err)
	}
	var remaining int
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id = ?`, genreID).Scan(ctx, &remaining); err != nil || remaining != 0 {
		t.Fatalf("genre operation count = %d, err = %v", remaining, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id = ?`, otherID).Scan(ctx, &remaining); err != nil || remaining != 0 {
		t.Fatalf("tools operation count = %d, err = %v", remaining, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id = ?`, freshGenreID).Scan(ctx, &remaining); err != nil || remaining != 1 {
		t.Fatalf("recent operation count = %d, err = %v", remaining, err)
	}

	receipt, err := repository.ReadOperationCompletionReceipt(ctx, genreID)
	if err != nil {
		t.Fatalf("read completion receipt: %v", err)
	}
	if receipt.Kind != "refresh_genre_catalog_v1" || receipt.Stage != "finished" ||
		!receipt.CreatedAt.Equal(expired.Add(-2*time.Minute)) || !receipt.UpdatedAt.Equal(expired) ||
		!receipt.FinishedAt.Equal(expired) {
		t.Fatalf("completion receipt = %+v", receipt)
	}
	var receipts int
	if err := db.NewRaw(`SELECT count(*) FROM operation_completion_receipt`).Scan(ctx, &receipts); err != nil || receipts != 2 {
		t.Fatalf("receipt count = %d, err = %v", receipts, err)
	}
	if _, err := repository.ReadOperationCompletionReceipt(ctx, freshGenreID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("recent operation receipt error = %v, want no rows", err)
	}
	if _, err := repository.ReadOperationCompletionReceipt(ctx, otherID); err != nil {
		t.Fatal(err)
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.GetOperation(ctx, lockedID); err != nil {
		t.Fatalf("committed claim lost its operation: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_artifact_cleanup_item
		SET state='succeeded', finished_at=now() WHERE operation_id=?`, lockedID); err != nil {
		t.Fatal(err)
	}
	analysisEnd := expired.Add(time.Minute)
	analysisID := seedCompletedOperation(t, ctx, repository, "analyze_source", "succeeded", analysisEnd)
	if _, err := db.ExecContext(ctx, `UPDATE scan_pipeline_analysis SET outcome='superseded',
		operation_id=?, settled_at=? WHERE scan_operation_id=?`, analysisID, expired.Add(time.Second), scanID); err != nil {
		t.Fatal(err)
	}
	// The analysis is settled, but matching has not acknowledged the group.
	groupID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO scan_pipeline_match_request
		(scan_operation_id,scan_attempt,group_id,generation,manual) VALUES (?,1,?,1,false)`, scanID, groupID); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.GetOperation(ctx, scanID); err != nil {
		t.Fatalf("scan lost before matching acknowledgement: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO scan_pipeline_match_admission
		(group_id,generation,acknowledged_at) VALUES (?,1,?)`, groupID, expired.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	// The unfrozen scan still includes delivery time after the analysis row is gone.
	if _, err := repository.ReadOperationCompletionReceipt(ctx, analysisID); err != nil {
		t.Fatal(err)
	}
	status, err := NewSourceInventoryRepository(db).ReadScanPipelineStatusReadOnly(ctx, scanID, 1)
	if err != nil || status.Frozen || status.FinishedAt == nil || !status.FinishedAt.Equal(analysisEnd) {
		t.Fatalf("scan completion after analysis cleanup = %+v, err = %v", status, err)
	}
	if err := repository.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ReadOperationCompletionReceipt(ctx, scanID); err != nil {
		t.Fatalf("settled scan receipt: %v", err)
	}
	if _, err := repository.ReadOperationCompletionReceipt(ctx, lockedID); err != nil {
		t.Fatalf("released operation receipt: %v", err)
	}
	// Worker and retry reads stay live-only: only the REST receipt fallback can
	// still answer for the deleted operation.
	if _, err := repository.GetOperation(ctx, genreID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted operation read error = %v, want no rows", err)
	}
}

func TestDeleteSucceededBeforeKeepsOperationWithoutReceiptOnRestrictPostgreSQL(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := NewSetupManagerRepository(db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	cutoff := now.Add(-24 * time.Hour)
	expired := now.Add(-48 * time.Hour)

	operationID := seedCompletedOperation(t, ctx, repository, "refresh_genre_catalog_v1", "succeeded", expired)
	if _, err := db.NewRaw(`
		INSERT INTO tools_execution_claim(operation_id, attempt, river_job_id, borrower, borrowed)
		VALUES (?, 1, 1, 'install', true)`, operationID).Exec(ctx); err != nil {
		t.Fatalf("seed dependent claim: %v", err)
	}

	freeID := seedCompletedOperation(t, ctx, repository, "move_tools_root", "succeeded", expired)
	analysisID := seedCompletedOperation(t, ctx, repository, "analyze_source", "failed", expired)
	var jobID int64
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,attempt,attempted_at)
		VALUES ('analyze_source_v1',jsonb_build_object('operation_id',?::text),'running',1,now())
		RETURNING id`, analysisID).Scan(ctx, &jobID); err != nil {
		t.Fatal(err)
	}
	if err := repository.DismissOperation(ctx, analysisID); err == nil {
		t.Fatal("dismissed a failed analysis before its worker stopped")
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, jobID); err != nil {
		t.Fatal(err)
	}
	if err := repository.DismissOperation(ctx, analysisID); err != nil {
		t.Fatal(err)
	}
	failedID := seedCompletedOperation(t, ctx, repository, "cleanup_source_analysis_artifacts", "failed", expired)
	if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_artifact_cleanup_item
		(artifact_id,operation_id,operation_attempt,job_id,relative_output_path,state)
		VALUES (?,?,1,1,'synthetic.flac','claimed')`, uuid.New(), failedID); err != nil {
		t.Fatal(err)
	}
	if err := repository.DismissOperation(ctx, failedID); err == nil {
		t.Fatal("dismissed a claimed cleanup")
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_artifact_cleanup_item
		SET state='succeeded', finished_at=now() WHERE operation_id=?`, failedID); err != nil {
		t.Fatal(err)
	}
	if err := repository.DismissOperation(ctx, failedID); err != nil {
		t.Fatal(err)
	}
	var items int
	if err := db.NewRaw("SELECT count(*) FROM source_analysis_artifact_cleanup_item WHERE operation_id=?", failedID).Scan(ctx, &items); err != nil || items != 0 {
		t.Fatalf("dismissed cleanup history = %d, err = %v", items, err)
	}
	if _, err := repository.ReadOperationCompletionReceipt(ctx, failedID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("dismissed failure receipt: %v", err)
	}
	if err := repository.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ReadOperationCompletionReceipt(ctx, freeID); err != nil {
		t.Fatalf("unrelated operation blocked by claim: %v", err)
	}
	if _, err := repository.ReadOperationCompletionReceipt(ctx, operationID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claimed operation receipt: %v", err)
	}
	// A new, unrecognised restrictive FK must still roll back the receipt.
	if _, err := db.ExecContext(ctx, "DELETE FROM tools_execution_claim WHERE operation_id=?", operationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE synthetic_hold (id uuid REFERENCES operation(id) ON DELETE RESTRICT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO synthetic_hold VALUES (?)", operationID); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteSucceededBefore(ctx, cutoff); err == nil {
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
