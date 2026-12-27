package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// RetireSourceAnalysisWorkArtifact is called by the exact borrower after all
// readers for this file have closed. A failed removal is recorded separately
// from the analysis result.
func (repository *SourceInventoryRepository) RetireSourceAnalysisWorkArtifact(
	ctx context.Context,
	workID uuid.UUID,
	delivery SourceAnalysisOperationDelivery,
	operationID uuid.UUID,
	remove func(workDirectory string, artifact SourceAnalysisArtifact) error,
) error {
	fence := SourceAnalysisArtifactFence{
		WorkID: workID, OperationID: operationID,
		OperationAttempt: delivery.Attempt, JobID: delivery.JobID,
	}
	if !validSourceAnalysisArtifactFence(fence) || remove == nil {
		return errors.New("retire staged source analysis artifact: invalid delivery or remover")
	}
	var removalErr error
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := advisoryXactLock(ctx, tx, true, toolsCoordinationNamespace, workDirectoryCoordinationLock); err != nil {
			return fmt.Errorf("lock staged work directory for retirement: %w", err)
		}
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		// A work can become invalidated during analysis; it still owns its
		// registered temporary input. Do not require a current source location.
		var work SourceAnalysisWork
		if err := tx.NewRaw(`SELECT source_root_id,relative_path FROM source_analysis_work WHERE id=? FOR UPDATE`, workID).Scan(ctx, &work); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("lock source analysis work for retirement: %w", err)
		}
		var liveID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM operation WHERE id=? AND kind='analyze_source'
			AND state='running' AND attempt=? AND river_job_id=? FOR UPDATE`,
			operationID, delivery.Attempt, delivery.JobID).Scan(ctx, &liveID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("lock source analysis delivery for retirement: %w", err)
		}
		var artifact SourceAnalysisArtifact
		if err := tx.NewRaw(`SELECT artifact.* FROM source_analysis_work_artifact_binding binding
			JOIN source_analysis_artifact artifact ON artifact.id=binding.artifact_id AND artifact.work_id=binding.work_id
			WHERE binding.work_id=? AND binding.borrower_operation_id=? AND binding.borrower_operation_attempt=?
			AND binding.borrower_job_id=? AND artifact.state='ready' FOR UPDATE OF binding,artifact`,
			workID, operationID, delivery.Attempt, delivery.JobID).Scan(ctx, &artifact); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("lock staged artifact for retirement: %w", err)
		}
		if !sourcefs.MatchesStagedArtifactPath(artifact.RelativeOutputPath, work.SourceRootID, workID, artifact.ID, work.RelativePath) {
			return errors.New("staged source analysis artifact has a noncanonical path")
		}
		var workDirectory string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`, settings.WorkDirectoryKey).Scan(ctx, &workDirectory); err != nil {
			return fmt.Errorf("read staged work directory for retirement: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM source_analysis_work_artifact_binding WHERE work_id=? AND artifact_id=?`, workID, artifact.ID).Exec(ctx); err != nil {
			return fmt.Errorf("release staged artifact binding: %w", err)
		}
		removalErr = remove(workDirectory, artifact)
		if removalErr != nil {
			_, err := tx.NewRaw(`UPDATE source_analysis_artifact
				SET state='cleanup_failed', cleanup_error=?, cleanup_at=now(), updated_at=now()
				WHERE id=?`, "The staged analysis artifact could not be cleaned up.", artifact.ID).Exec(ctx)
			return err
		}
		// If a crash prevents this commit, recovery still owns the registered
		// leaf. Reconciliation treats an already absent leaf as cleaned.
		_, err := tx.NewRaw(`DELETE FROM source_analysis_artifact WHERE id=?`, artifact.ID).Exec(ctx)
		if err != nil || artifact.OwnerOperationID == operationID {
			return err
		}
		return deleteOrphanedArtifactExecution(ctx, tx.Tx, &artifact)
	})
	return errors.Join(err, removalErr)
}

func deleteOrphanedArtifactExecution(ctx context.Context, tx *sql.Tx, artifact *SourceAnalysisArtifact) error {
	args := []any{artifact.WorkID, artifact.OwnerOperationID, artifact.OwnerOperationAttempt, artifact.OwnerJobID}
	// Wait for history deletion, or keep the creator locked until commit so
	// history cleanup can see the artifact removal when it takes ownership.
	var locked int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM source_analysis_work_execution
		WHERE work_id=$1 AND operation_id=$2 AND operation_attempt=$3 AND job_id=$4
		AND NOT EXISTS (SELECT 1 FROM operation WHERE id=$2 FOR KEY SHARE)
		FOR UPDATE`, args...).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock orphaned artifact execution: %w", err)
	}
	// A separate READ COMMITTED snapshot sees sibling removals committed
	// while waiting for the execution lock. Never null out a borrower.
	_, err = tx.ExecContext(ctx, `DELETE FROM source_analysis_work_execution
		WHERE work_id=$1 AND operation_id=$2 AND operation_attempt=$3 AND job_id=$4
		AND NOT EXISTS (SELECT 1 FROM source_analysis_artifact
			WHERE work_id=$1 AND owner_operation_id=$2 AND owner_operation_attempt=$3 AND owner_job_id=$4)
		AND NOT EXISTS (SELECT 1 FROM source_analysis_work_artifact_binding
			WHERE work_id=$1 AND borrower_operation_id=$2 AND borrower_operation_attempt=$3 AND borrower_job_id=$4)`, args...)
	if err != nil {
		return fmt.Errorf("delete orphaned artifact execution: %w", err)
	}
	return nil
}

// RetireIdleSourceAnalysisArtifacts detaches temporary inputs left behind by
// settled or recovered work and returns the number detached. The cleanup
// worker performs the actual unlink.
func (repository *SetupManagerRepository) RetireIdleSourceAnalysisArtifacts(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 500 {
		return 0, errors.New("retire idle staged artifacts: invalid limit")
	}
	var retired int64
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		var workIDs []uuid.UUID
		if err := tx.NewRaw(`SELECT work.id FROM source_analysis_work work
			JOIN source_analysis_work_artifact_binding binding ON binding.work_id=work.id
			JOIN source_analysis_artifact artifact ON artifact.id=binding.artifact_id AND artifact.state='ready'
			WHERE binding.borrower_operation_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM operation_source_work_hold hold JOIN operation owner ON owner.id=hold.operation_id
				WHERE hold.work_id=work.id AND owner.state IN ('queued','running'))
			ORDER BY work.id LIMIT ? FOR UPDATE OF work SKIP LOCKED`, limit).Scan(ctx, &workIDs); err != nil {
			return fmt.Errorf("lock idle staged analysis work: %w", err)
		}
		if len(workIDs) == 0 {
			return nil
		}
		result, err := tx.NewRaw(`WITH retired AS (
			UPDATE source_analysis_artifact artifact SET state='cleanup_eligible', updated_at=now()
			FROM source_analysis_work_artifact_binding binding
			WHERE binding.work_id IN (?) AND binding.borrower_operation_id IS NULL
			AND artifact.id=binding.artifact_id AND artifact.state='ready'
			AND NOT EXISTS (SELECT 1 FROM operation_source_work_hold hold JOIN operation owner ON owner.id=hold.operation_id
				WHERE hold.work_id=binding.work_id AND owner.state IN ('queued','running'))
			RETURNING artifact.id
		) DELETE FROM source_analysis_work_artifact_binding binding USING retired
			WHERE binding.artifact_id=retired.id AND binding.borrower_operation_id IS NULL`, bun.List(workIDs)).Exec(ctx)
		if err != nil {
			return fmt.Errorf("retire idle staged analysis work: %w", err)
		}
		retired, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count retired staged analysis work: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return retired, nil
}
