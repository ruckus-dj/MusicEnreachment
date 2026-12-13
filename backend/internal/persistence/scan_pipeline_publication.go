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
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_publication_request SET settled_at=clock_timestamp()
		WHERE output_epoch=? AND position_id=? AND generation<=? AND settled_at IS NULL`,
		epoch, position, generation).Exec(ctx); err != nil {
		return fmt.Errorf("settle scan publication reconciliation: %w", err)
	}
	return nil
}

// Persist the current failure's disposition while the failed attempt owns the
// position. A provider refresh covers only the generation it actually observed;
// other retained attempts block the dirty work visible at failure. Previously
// settled requests keep their disposition across retries; the operation's
// frozen history does not prevent a later attempt from settling new requests.
func recordScanPipelinePublicationManual(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, failed *Operation) error {
	current, err := lockPublicationReconciliationRequest(ctx, tx, attempt.Epoch, attempt.PositionID)
	if err != nil || !current {
		return err
	}
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_publication_request AS scan
		SET settled_at=GREATEST(op.finished_at,clock_timestamp()), manual=true
		FROM publication_reconciliation_request r
		JOIN track_publication_attempt a ON a.epoch=r.output_epoch AND a.position_id=r.position_id
		JOIN operation op ON op.id=a.operation_id
		WHERE op.id=? AND op.attempt=? AND op.river_job_id=? AND op.state='failed' AND op.finished_at=?
		  AND a.epoch=? AND a.position_id=? AND a.candidate_generation=?
		  AND scan.output_epoch=r.output_epoch AND scan.position_id=r.position_id
		  AND scan.settled_at IS NULL AND scan.generation>r.reconciled_generation
		  AND scan.generation<=LEAST(r.requested_generation,
			COALESCE(NULLIF((`+publicationRefreshObservedGeneration+`)::bigint,0),r.requested_generation))`,
		failed.ID, failed.Attempt, failed.RiverJobID, failed.FinishedAt,
		attempt.Epoch, attempt.PositionID, attempt.CandidateGeneration).Exec(ctx); err != nil {
		return fmt.Errorf("record manual disposition for covered publication reconciliation: %w", err)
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
