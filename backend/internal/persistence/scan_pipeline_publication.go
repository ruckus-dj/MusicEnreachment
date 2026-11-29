package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func recordScanPipelinePublication(ctx context.Context, tx bun.IDB, parent, child uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication
		SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end WHERE operation_id=?)
		ON CONFLICT DO NOTHING`, parent, child, parent).Exec(ctx); err != nil {
		return fmt.Errorf("attribute automatic publication operation: %w", err)
	}
	return nil
}

// The caller owns the position reconciliation requests just written. The
// pending event may already exist: coalescing does not spawn another job.
func recordScanPipelinePublicationEvents(ctx context.Context, tx bun.IDB, parent, epoch uuid.UUID, positions []uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication
		SELECT ?,event.operation_id FROM publication_reconciliation_event event
		WHERE event.output_epoch=? AND event.position_id IN (?) AND event.state='pending'
		  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end WHERE operation_id=?)
		ON CONFLICT DO NOTHING`, parent, epoch, bun.List(positions), parent).Exec(ctx); err != nil {
		return fmt.Errorf("attribute publication reconciliation signal: %w", err)
	}
	return nil
}

func recordScanPipelineParkedPublicationSuccessor(ctx context.Context, tx bun.IDB, epoch, position, operationID uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication
		SELECT previous.operation_id,?
		FROM publication_reconciliation_event previous JOIN operation prior ON prior.id=previous.operation_id
		WHERE previous.output_epoch=? AND previous.position_id=? AND previous.state='completed'
		  AND prior.stage='waiting' AND prior.safe_error=?
		  AND EXISTS (SELECT 1 FROM scan_pipeline_publication edge WHERE edge.operation_id=previous.operation_id)
		  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_publication edge WHERE edge.parent_operation_id=previous.operation_id)
		  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end ending WHERE ending.operation_id=previous.operation_id)
		ON CONFLICT DO NOTHING`, operationID, epoch, position, PublicationReconciliationBusyAttemptReason).Exec(ctx); err != nil {
		return fmt.Errorf("attribute resumed publication reconciliation: %w", err)
	}
	return nil
}

func recordScanPipelinePublicationManual(ctx context.Context, tx bun.IDB, epoch, position uuid.UUID, failed *Operation) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at,manual)
		SELECT op.id,op.stage,GREATEST(op.finished_at,?),true
		FROM publication_reconciliation_event event JOIN operation op ON op.id=event.operation_id
		WHERE event.output_epoch=? AND event.position_id=? AND event.state='completed'
		  AND op.stage='waiting' AND op.safe_error=?
		  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_publication WHERE parent_operation_id=op.id)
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
