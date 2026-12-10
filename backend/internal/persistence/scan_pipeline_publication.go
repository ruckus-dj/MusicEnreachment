package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Migrated delivery rows remain in operation history, but the pending request
// or its real publication successor now owns any live issue.
const currentPublicationReconciliationVisible = `NOT (op.kind='publication_reconcile_v1' AND (
	op.stage='retired' OR (op.stage='waiting' AND EXISTS (
		SELECT 1 FROM scan_pipeline_publication_request request WHERE request.parent_operation_id=op.id
	))
))`

func recordScanPipelinePublication(ctx context.Context, tx bun.IDB, parent, child uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication
		SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end WHERE operation_id=?)
		ON CONFLICT DO NOTHING`, parent, child, parent).Exec(ctx); err != nil {
		return fmt.Errorf("attribute automatic publication operation: %w", err)
	}
	return nil
}

// The caller owns the position reconciliation requests just written. Record
// their generations so a scan does not start following unrelated later work.
func recordScanPipelinePublicationEvents(ctx context.Context, tx bun.IDB, parent, epoch uuid.UUID, positions []uuid.UUID) error {
	if parent == uuid.Nil || len(positions) == 0 {
		return nil
	}
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication_request
		(parent_operation_id,output_epoch,position_id,generation)
		SELECT ?,request.output_epoch,request.position_id,request.requested_generation
		FROM publication_reconciliation_request request
		WHERE request.output_epoch=? AND request.position_id IN (?)
		  AND request.requested_generation>request.reconciled_generation
		  AND EXISTS (SELECT 1 FROM publication_reconciliation_dirty_scope scope
			WHERE scope.output_epoch=request.output_epoch AND scope.position_id=request.position_id)
		  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end WHERE operation_id=?)
		ON CONFLICT DO NOTHING`, parent, epoch, bun.List(positions), parent).Exec(ctx); err != nil {
		return fmt.Errorf("attribute pending publication reconciliation: %w", err)
	}
	return nil
}

// Link the publication during admission, but leave the request pending. An
// admitted operation might handle just one scope; another scope can still need
// an automatic update after the attempt releases the position.
func linkScanPipelinePublicationReconciliation(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, generation int64, successor uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id)
		SELECT parent_operation_id,? FROM scan_pipeline_publication_request
		WHERE output_epoch=? AND position_id=? AND generation<=? AND settled_at IS NULL
		  AND parent_operation_id<>?
		ON CONFLICT DO NOTHING`, successor, epoch, position, generation, successor).Exec(ctx); err != nil {
		return fmt.Errorf("attribute admitted publication to pending reconciliation: %w", err)
	}
	return nil
}

// Settle provenance only in the transaction that acknowledges all work
// covered by the revalidated generation.
func settleScanPipelinePublicationReconciliation(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, generation int64) error {
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_publication_request SET settled_at=now()
		WHERE output_epoch=? AND position_id=? AND generation<=? AND settled_at IS NULL`,
		epoch, position, generation).Exec(ctx); err != nil {
		return fmt.Errorf("settle scan publication reconciliation: %w", err)
	}
	return nil
}

func recordScanPipelinePublicationManual(ctx context.Context, tx bun.IDB, epoch, position uuid.UUID, failed *Operation) error {
	// Explicit retry must not turn a manual dependency back into automatic work
	// for a scan whose terminal status has not been read yet.
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_publication_request
		SET settled_at=?,manual=true WHERE output_epoch=? AND position_id=? AND settled_at IS NULL`,
		failed.FinishedAt, epoch, position).Exec(ctx); err != nil {
		return fmt.Errorf("record manual pending publication update before explicit retry: %w", err)
	}
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at,manual)
		SELECT op.id,op.stage,GREATEST(op.finished_at,?),true
		FROM publication_reconciliation_event event JOIN operation op ON op.id=event.operation_id
		WHERE event.output_epoch=? AND event.position_id=? AND event.state='completed'
		  AND op.stage='waiting' AND op.safe_error=?
		  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_publication WHERE parent_operation_id=op.id)
		  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_publication_request WHERE parent_operation_id=op.id)
		ON CONFLICT DO NOTHING`, failed.FinishedAt, epoch, position, PublicationReconciliationBusyAttemptReason).Exec(ctx); err != nil {
		return fmt.Errorf("record manual publication blocker before explicit retry: %w", err)
	}
	return nil
}

func recordScanPipelineAlbum(ctx context.Context, tx bun.IDB, operationID uuid.UUID, jobID int64) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id)
		SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end WHERE operation_id=?)`,
		operationID, jobID, operationID).Exec(ctx); err != nil {
		return fmt.Errorf("attribute automatic album publication job: %w", err)
	}
	return nil
}

func recordScanPipelineRecheckPublication(ctx context.Context, tx bun.IDB, recheckID, publicationID uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication
		SELECT local_apply_operation_id,? FROM matching_local_recheck WHERE id=?
		ON CONFLICT DO NOTHING`, publicationID, recheckID).Exec(ctx); err != nil {
		return fmt.Errorf("attribute automatic recheck publication: %w", err)
	}
	return nil
}
