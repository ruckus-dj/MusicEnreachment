package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// sourceAnalysisArtifactCleanupArgs has the same wire contract as the cleanup
// worker's arguments, without introducing a persistence-to-service dependency.
type sourceAnalysisArtifactCleanupArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (sourceAnalysisArtifactCleanupArgs) Kind() string { return SourceAnalysisArtifactCleanupJobKind }

// ResumeSourceAnalysisArtifactCleanupTx retires and enqueues cleanup only for
// the supplied work. Call after releasing the exact delivery's borrower binding
// and its work holds, in the same transaction. The caller must acquire the
// output admission gate and then the cleanup reservation lock before locking
// work, operation, binding, or artifact rows. Use
// LockSourceAnalysisArtifactCleanupReservationsTx for the latter.
//
// Active holds and borrowers are never disturbed. Already eligible artifacts
// are resumed as well, but failed removals remain subject to explicit retry.
func ResumeSourceAnalysisArtifactCleanupTx(ctx context.Context, tx bun.Tx, workIDs []uuid.UUID, client RiverInserter) error {
	if len(workIDs) == 0 {
		return nil
	}
	if client == nil {
		return fmt.Errorf("resume staged artifact cleanup: River client is required")
	}
	for _, id := range workIDs {
		if id == uuid.Nil {
			return fmt.Errorf("resume staged artifact cleanup: invalid work identifier")
		}
	}
	var locked []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM source_analysis_work WHERE id IN (?) ORDER BY id FOR UPDATE`, bun.List(workIDs)).Scan(ctx, &locked); err != nil {
		return fmt.Errorf("lock staged analysis work for cleanup: %w", err)
	}
	if len(locked) == 0 {
		return nil
	}
	if _, err := tx.NewRaw(`WITH retired AS (
		UPDATE source_analysis_artifact artifact SET state='cleanup_eligible', updated_at=now()
		FROM source_analysis_work_artifact_binding binding
		WHERE binding.work_id IN (?) AND binding.borrower_operation_id IS NULL
		AND artifact.id=binding.artifact_id AND artifact.work_id=binding.work_id AND artifact.state='ready'
		AND NOT EXISTS (SELECT 1 FROM operation_source_work_hold hold JOIN operation owner ON owner.id=hold.operation_id
			WHERE hold.work_id=binding.work_id AND owner.state IN ('queued','running'))
		RETURNING artifact.id
	) DELETE FROM source_analysis_work_artifact_binding binding USING retired
		WHERE binding.artifact_id=retired.id AND binding.borrower_operation_id IS NULL`, bun.List(locked)).Exec(ctx); err != nil {
		return fmt.Errorf("retire exact staged analysis work: %w", err)
	}
	var candidates []uuid.UUID
	if err := tx.NewRaw(`SELECT artifact.id FROM source_analysis_artifact artifact
		WHERE artifact.work_id IN (?) AND artifact.state='cleanup_eligible'
		AND NOT EXISTS (SELECT 1 FROM operation_source_work_hold hold JOIN operation owner ON owner.id=hold.operation_id
			WHERE hold.work_id=artifact.work_id AND owner.state IN ('queued','running'))
		ORDER BY artifact.id`, bun.List(locked)).Scan(ctx, &candidates); err != nil {
		return fmt.Errorf("select exact staged cleanup candidates: %w", err)
	}
	if len(candidates) == 0 {
		return nil
	}
	eligible, err := eligibleCleanupArtifactIDs(ctx, tx.Tx, candidates, true)
	if err != nil {
		return err
	}
	const batchSize = 500
	for len(eligible) > 0 {
		size := min(len(eligible), batchSize)
		ids := eligible[:size]
		eligible = eligible[size:]
		snapshot, err := json.Marshal(SourceAnalysisArtifactCleanupSnapshot{ArtifactIDs: ids})
		if err != nil {
			return fmt.Errorf("marshal cleanup snapshot: %w", err)
		}
		operationID := uuid.New()
		result, err := client.InsertTx(ctx, tx.Tx, sourceAnalysisArtifactCleanupArgs{OperationID: operationID},
			&river.InsertOpts{Queue: MaintenanceQueue, MaxAttempts: 1})
		if err != nil {
			return fmt.Errorf("insert cleanup River job: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO operation
			(id,kind,state,stage,input_snapshot,attempt,river_job_id)
			VALUES (?,?,'queued','queued',?::jsonb,1,?)`,
			operationID, SourceAnalysisArtifactCleanupOperationKind, string(snapshot), result.Job.ID).Exec(ctx); err != nil {
			return fmt.Errorf("insert cleanup operation: %w", err)
		}
	}
	return nil
}

// LockSourceAnalysisArtifactCleanupReservationsTx serializes cleanup admission
// with explicit cleanup requests. Acquire it after the output admission gate
// and before any work or artifact row locks.
func LockSourceAnalysisArtifactCleanupReservationsTx(ctx context.Context, tx bun.Tx) error {
	if _, err := tx.NewRaw(`SELECT pg_advisory_xact_lock(?, 0)`, cleanupDeliveryLockNamespace).Exec(ctx); err != nil {
		return fmt.Errorf("lock staged cleanup reservations: %w", err)
	}
	return nil
}
