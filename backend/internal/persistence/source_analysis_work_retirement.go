package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// New work always starts attached. Existing work can only lose its attachment.
func insertAttachedSourceAnalysisWork(ctx context.Context, tx bun.Tx, work *SourceAnalysisWork) error {
	if work.InvalidatedAt != nil || (work.CurrentLocationID != nil && *work.CurrentLocationID != work.LocationID) {
		return ErrSourceAnalysisStale
	}
	locationID := work.LocationID
	work.CurrentLocationID = &locationID
	if _, err := tx.NewInsert().Model(work).Exec(ctx); err != nil {
		return err
	}
	return artistSearchWorkChanged(ctx, tx, work.ID)
}

// retireSourceAnalysisWork detaches one immutable work identity from live
// inventory. Work with retained artifacts remains as a permanent tombstone;
// artifact-free work is deleted after its steps and unreferenced fingerprint
// results have been cleaned up.
func retireSourceAnalysisWork(ctx context.Context, tx bun.IDB, workID uuid.UUID) error {
	if workID == uuid.Nil {
		return fmt.Errorf("retire source analysis work: work identity is required")
	}
	var work SourceAnalysisWork
	if err := tx.NewRaw(`SELECT * FROM source_analysis_work WHERE id=? FOR UPDATE`, workID).Scan(ctx, &work); err != nil {
		return fmt.Errorf("retire source analysis work: read work: %w", err)
	}
	if work.InvalidatedAt != nil {
		return nil
	}
	held, err := sourceHoldExists(ctx, tx, work.SourceRootID, work.LocationID, workID)
	if err != nil {
		return fmt.Errorf("retire source analysis work: check publication holds: %w", err)
	}
	if held {
		return fmt.Errorf("retire source analysis work: work has a publication hold")
	}
	var active bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM operation_source_work_hold hold
		JOIN operation ON operation.id=hold.operation_id
		WHERE hold.work_id=? AND operation.state IN ('queued','running'))`, workID).Scan(ctx, &active); err != nil {
		return fmt.Errorf("retire source analysis work: check active work holds: %w", err)
	}
	if active {
		return fmt.Errorf("retire source analysis work: %w", ErrSourceRootActiveAnalysis)
	}
	if err := supersedeScanPipelineAnalysis(ctx, tx, workID, false); err != nil {
		return err
	}
	if err := deleteSourceWorkVariantIdentities(ctx, tx, []uuid.UUID{workID}); err != nil {
		return fmt.Errorf("retire source analysis work: delete variant identity: %w", err)
	}
	var resultIDs []uuid.UUID
	if err := tx.NewRaw(`SELECT success_fingerprint_result_id FROM source_analysis_step
		WHERE work_id=? AND success_fingerprint_result_id IS NOT NULL`, workID).Scan(ctx, &resultIDs); err != nil {
		return fmt.Errorf("retire source analysis work: read fingerprint references: %w", err)
	}
	var metadataResultIDs []uuid.UUID
	if err := tx.NewRaw(`SELECT success_metadata_result_id FROM source_analysis_step
		WHERE work_id=? AND success_metadata_result_id IS NOT NULL`, workID).Scan(ctx, &metadataResultIDs); err != nil {
		return fmt.Errorf("retire source analysis work: read metadata references: %w", err)
	}
	if _, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `DELETE FROM source_analysis_step WHERE work_id=?`, workID).Exec(ctx); err != nil {
		return fmt.Errorf("retire source analysis work: delete steps: %w", err)
	}
	var hasArtifacts bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM source_analysis_artifact WHERE work_id=?)`, workID).Scan(ctx, &hasArtifacts); err != nil {
		return fmt.Errorf("retire source analysis work: check retained artifacts: %w", err)
	}
	if hasArtifacts {
		if _, err := artistSearchWrite(tx, artistSearchWorkMutation, `UPDATE source_analysis_work SET current_location_id=NULL WHERE id=?`, workID).Exec(ctx); err != nil {
			return fmt.Errorf("retire source analysis work: detach retained work: %w", err)
		}
	} else {
		if err := notifyRelatedOperationChanges(ctx, tx, `target_work_id=?`, workID); err != nil {
			return err
		}
		if _, err := artistSearchWrite(tx, artistSearchWorkMutation, `DELETE FROM source_analysis_work WHERE id=?`, workID).Exec(ctx); err != nil {
			return fmt.Errorf("retire source analysis work: delete work: %w", err)
		}
	}
	for _, resultID := range resultIDs {
		if err := deleteUnreferencedSourceFingerprintResult(ctx, tx, resultID); err != nil {
			return err
		}
	}
	for _, resultID := range metadataResultIDs {
		if err := deleteUnreferencedSourceMetadataResult(ctx, tx, resultID); err != nil {
			return err
		}
	}
	return nil
}
