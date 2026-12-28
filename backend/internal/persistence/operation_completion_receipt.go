package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// OperationCompletionReceipt is the minimal terminal projection retained after
// a successful operation row is physically deleted. It intentionally excludes
// the input snapshot, targets, progress, safe error, and River identity:
// deletion must not copy the operation into a second history.
type OperationCompletionReceipt struct {
	bun.BaseModel `bun:"table:operation_completion_receipt"`

	OperationID uuid.UUID `bun:"operation_id,pk,type:uuid"`
	Kind        string    `bun:"kind"`
	Stage       string    `bun:"stage"`
	CreatedAt   time.Time `bun:"created_at"`
	UpdatedAt   time.Time `bun:"updated_at"`
	FinishedAt  time.Time `bun:"finished_at"`
}

// ReadOperationCompletionReceipt reads the receipt of a physically deleted
// successful operation. Worker and retry reads still require a live operation.
func (repository *SetupManagerRepository) ReadOperationCompletionReceipt(ctx context.Context, id uuid.UUID) (*OperationCompletionReceipt, error) {
	if id == uuid.Nil {
		return nil, fmt.Errorf("read operation completion receipt: operation is required")
	}
	receipt := new(OperationCompletionReceipt)
	if err := repository.db.NewSelect().Model(receipt).Where("operation_id = ?", id).Scan(ctx); err != nil {
		return nil, fmt.Errorf("read operation completion receipt: %w", err)
	}
	return receipt, nil
}

// Lock candidates before checking dependencies. At READ COMMITTED a writer
// can commit a claim after the locking SELECT takes its snapshot but before
// it reaches that operation. The DELETE must use a fresh statement snapshot.
// The predicate is application-owned SQL. Its value is bound separately.
func (repository *SetupManagerRepository) deleteOperationHistory(ctx context.Context, predicate string, arg any) (int64, error) {
	var deleted int64
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var ids []uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM operation WHERE `+predicate+` FOR UPDATE SKIP LOCKED`, arg).Scan(ctx, &ids); err != nil {
			return fmt.Errorf("lock terminal operations: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		ids, err := excludeUnsettledScans(ctx, tx, ids)
		if err != nil || len(ids) == 0 {
			return err
		}
		result, err := tx.NewRaw(operationHistoryDeleteSQL(`
			DELETE FROM operation WHERE id IN (?) AND `+operationHistoryDeletionAllowedSQL), bun.List(ids)).Exec(ctx)
		if err != nil {
			return err
		}
		deleted, err = result.RowsAffected()
		return err
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// Deleting the scan cascades through every attempt. Lock the runs against
// new attribution links and check automatic settlement, including work that
// outlives enumeration and grouping. A missing proof keeps the entire scan.
func excludeUnsettledScans(ctx context.Context, tx bun.Tx, ids []uuid.UUID) ([]uuid.UUID, error) {
	var attempts []struct {
		ScanOperationID uuid.UUID
		ScanAttempt     int
	}
	if err := tx.NewRaw(`SELECT scan_operation_id, scan_attempt FROM scan_pipeline_run
		WHERE scan_operation_id IN (?) ORDER BY scan_operation_id, scan_attempt FOR UPDATE`, bun.List(ids)).Scan(ctx, &attempts); err != nil {
		return nil, fmt.Errorf("lock scan attempts for history cleanup: %w", err)
	}
	if len(attempts) == 0 {
		return ids, nil
	}
	retain := make(map[uuid.UUID]bool)
	for _, attempt := range attempts {
		id := attempt.ScanOperationID
		if retain[id] {
			continue
		}
		status, err := readScanPipelineStatusTx(ctx, tx, id, attempt.ScanAttempt, false)
		if err != nil {
			return nil, fmt.Errorf("check scan %s attempt %d before history cleanup: %w", id, attempt.ScanAttempt, err)
		}
		retain[id] = status.CompletionState != ScanPipelineCompletionComplete || status.FinishedAt == nil
	}
	return slices.DeleteFunc(ids, func(id uuid.UUID) bool { return retain[id] }), nil
}

// operationHistoryDeleteSQL records exactly the successes returned by DELETE.
// A constraint error aborts the delete, receipt and notification together.
// Failed dismissals and obsolete non-successful runs leave no positive receipt.
func operationHistoryDeleteSQL(write string) string {
	return `WITH operation_write AS (` + write + `
		RETURNING id, kind, state, stage, created_at, updated_at, finished_at,
			provider_explicit_refresh, provider_source_id, provider_configuration_identity, provider_cache_key,
			provider_result_kind, provider_result_epoch, provider_execution_epoch, provider_result_generation, provider_result_digest,
			CASE WHEN kind='provider_release_lookup' AND provider_explicit_refresh THEN input_snapshot END AS input_snapshot
	), cleanup_history AS (
		DELETE FROM source_analysis_artifact_cleanup_item item USING operation_write op
		WHERE item.operation_id=op.id AND item.state IN ('succeeded','failed')
	), execution_history AS (
		DELETE FROM source_analysis_work_execution execution USING operation_write op
		WHERE execution.operation_id=op.id AND NOT EXISTS (
			SELECT FROM source_analysis_artifact artifact
			WHERE artifact.work_id=execution.work_id AND artifact.owner_operation_id=execution.operation_id
			  AND artifact.owner_operation_attempt=execution.operation_attempt AND artifact.owner_job_id=execution.job_id
		)
	), receipts AS (
		INSERT INTO operation_completion_receipt (operation_id, kind, stage, created_at, updated_at, finished_at)
		SELECT id, kind, stage, created_at, updated_at, finished_at
		FROM operation_write WHERE state='succeeded'
		RETURNING operation_id
	), refresh_receipts AS (
		INSERT INTO catalog_match_refresh_receipt (operation_id, request_id, release_id, lookup_operation_id,
			token_digest, edition_id, mbid, authority, owner_revision, output_epoch, provider_source_id,
			provider_configuration_identity, response_saved, ack_generation, ack_digest)
		SELECT op.id, ` + catalogRefreshEvidenceSQL + `
		FROM operation_write op JOIN receipts ON receipts.operation_id=op.id
		WHERE op.kind='provider_release_lookup' AND op.provider_explicit_refresh
			AND op.input_snapshot->>'catalog_match_refresh' IS NOT NULL
			AND op.provider_cache_key='release-lookup:'||(op.input_snapshot->>'mbid')
	)
	SELECT ` + operationChangeNotifySQL + ` FROM operation_write`
}

// Both dismissal and expiry must leave live execution and recovery owners
// intact. A completed analysis execution can still identify a staged artifact,
// but only acquisition or borrowing needs the live operation. Output reset
// journals are keyed by reset token and carry their own cleanup outcomes.
const operationHistoryDeletionAllowedSQL = `
	(kind <> 'delete_library_v1' OR (state='succeeded' AND input_snapshot->'residual_publication_ids'='[]'::jsonb))
	AND NOT EXISTS (SELECT FROM tools_execution_claim WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT FROM operation_source_work_hold WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT FROM operation_tool_read_hold WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT FROM source_analysis_step WHERE execution_operation_id=operation.id)
	-- Settlement can commit while the worker still holds staged files.
	-- Keep the same delivery witnesses used by source-root deletion.
	AND (kind <> 'analyze_source' OR NOT EXISTS (
		SELECT FROM river_job job WHERE job.state='running' AND (
			(job.kind='analyze_source_v1' AND (job.id=operation.river_job_id OR job.args->>'operation_id'=operation.id::text))
			OR EXISTS (SELECT FROM source_analysis_work_execution execution
				WHERE execution.operation_id=operation.id AND execution.job_id=job.id)
		)
	))
	AND NOT EXISTS (SELECT FROM source_analysis_artifact WHERE owner_operation_id=operation.id AND state='acquiring')
	AND NOT EXISTS (SELECT FROM source_analysis_work_artifact_binding WHERE borrower_operation_id=operation.id)
	AND NOT EXISTS (SELECT FROM source_analysis_artifact_cleanup_item WHERE operation_id=operation.id AND state='claimed')
	AND NOT EXISTS (SELECT FROM scan_pipeline_run WHERE scan_operation_id=operation.id AND grouping_pending)
	AND (` + matchingHistoryDeletionAllowedSQL + `)
	AND (` + publicationHistoryDeletionAllowedSQL + `)`
