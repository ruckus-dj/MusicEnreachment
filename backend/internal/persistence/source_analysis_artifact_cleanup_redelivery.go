package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// RestoreMissingSourceAnalysisArtifactCleanupDelivery re-delivers a never-started
// cleanup whose exact job is gone. It preserves the operation and its confirmed
// artifact set; only the delivery fence changes. Existing River rows (even
// terminal ones) and any evidence of execution preclude automatic redelivery.
func (repository *SetupManagerRepository) RestoreMissingSourceAnalysisArtifactCleanupDelivery(
	ctx context.Context,
	operationID uuid.UUID,
	attempt int,
	jobID *int64,
) (bool, error) {
	var restored bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		var snapshot []byte
		err := tx.NewRaw(`SELECT input_snapshot FROM operation
			WHERE id=? AND kind=? AND state='queued' AND stage='queued' AND started_at IS NULL
			AND attempt=? AND river_job_id IS NOT DISTINCT FROM ?::bigint FOR UPDATE`,
			operationID, SourceAnalysisArtifactCleanupOperationKind, attempt, jobID).Scan(ctx, &snapshot)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock queued staged cleanup for redelivery: %w", err)
		}
		// Worker startup and claims use the operation fence. After its row is
		// locked, neither can race this check and the replacement fence.
		var hasDeliveryOrEvidence bool
		err = tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM river_job WHERE id=?)
			OR EXISTS (SELECT 1 FROM source_analysis_artifact_cleanup_item WHERE operation_id=?)`,
			jobID, operationID).Scan(ctx, &hasDeliveryOrEvidence)
		if err != nil {
			return fmt.Errorf("check staged cleanup job and prior execution evidence: %w", err)
		}
		if hasDeliveryOrEvidence {
			return nil
		}
		if _, err := decodeCleanupArtifactIDs(snapshot); err != nil {
			return err
		}
		if repository.riverInserter == nil {
			return errors.New("restore staged cleanup delivery: River client is required")
		}
		args := sourceAnalysisArtifactCleanupArgs{OperationID: operationID}
		result, err := repository.riverInserter.InsertTx(ctx, tx.Tx, args,
			&river.InsertOpts{Queue: MaintenanceQueue, MaxAttempts: 1})
		if err != nil {
			return fmt.Errorf("insert replacement staged cleanup delivery: %w", err)
		}
		if result == nil || result.Job == nil || result.Job.ID < 1 {
			return errors.New("replacement staged cleanup delivery has no job identity")
		}
		updated, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET attempt=attempt+1,river_job_id=?,updated_at=now()
			WHERE id=?`), result.Job.ID, operationID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("replace staged cleanup delivery fence: %w", err)
		}
		if err := requireOneRow(updated, "replace staged cleanup delivery fence"); err != nil {
			return err
		}
		restored = true
		return nil
	})
	return restored && err == nil, err
}

// CatchUpMissingSourceAnalysisArtifactCleanupDeliveries retries deferred and
// missed redeliveries after listener reconnects or a tools installation ends.
func (repository *SetupManagerRepository) CatchUpMissingSourceAnalysisArtifactCleanupDeliveries(ctx context.Context, jobID int64) error {
	const pageSize = 128
	type candidate struct {
		ID         uuid.UUID
		Attempt    int
		RiverJobID *int64
	}
	var after uuid.UUID
	for {
		var candidates []candidate
		err := repository.db.NewRaw(`SELECT operation.id,operation.attempt,operation.river_job_id
			FROM operation WHERE operation.id>? AND kind=? AND state='queued' AND stage='queued' AND started_at IS NULL
			AND (?=0 OR operation.river_job_id=?)
			AND NOT EXISTS (SELECT 1 FROM river_job WHERE id=operation.river_job_id)
			AND NOT EXISTS (SELECT 1 FROM source_analysis_artifact_cleanup_item WHERE operation_id=operation.id)
			ORDER BY operation.id LIMIT ?`, after, SourceAnalysisArtifactCleanupOperationKind, jobID, jobID, pageSize).Scan(ctx, &candidates)
		if err != nil {
			return fmt.Errorf("list staged cleanups missing deliveries: %w", err)
		}
		for _, candidate := range candidates {
			if _, err := repository.RestoreMissingSourceAnalysisArtifactCleanupDelivery(
				ctx,
				candidate.ID,
				candidate.Attempt,
				candidate.RiverJobID,
			); err != nil {
				return err
			}
			after = candidate.ID
		}
		if len(candidates) < pageSize {
			return nil
		}
	}
}

// RecoverTerminalSourceAnalysisArtifactCleanupDeliveries settles exhausted
// staged cleanup attempts without inferring the outcome of an interrupted
// unlink. The recovery session takes the same per-operation lock as the worker.
// jobID=0 catches missed terminal notifications.
func (repository *SetupManagerRepository) RecoverTerminalSourceAnalysisArtifactCleanupDeliveries(ctx context.Context, jobID int64) error {
	const pageSize = 128
	var after uuid.UUID
	for {
		var candidates []Operation
		err := repository.db.NewRaw(`SELECT op.id,op.attempt,op.river_job_id
			FROM operation op LEFT JOIN river_job job ON job.id=op.river_job_id
			WHERE op.id>? AND op.kind=? AND op.state IN ('queued','running')
			AND op.river_job_id IS NOT NULL AND (?=0 OR op.river_job_id=?)
			AND ((job.id IS NULL AND op.state='running')
				OR (job.kind=? AND job.state IN ('completed','cancelled','discarded') AND job.args->>'operation_id'=op.id::text))
			ORDER BY op.id LIMIT ?`, after, SourceAnalysisArtifactCleanupOperationKind,
			jobID, jobID, SourceAnalysisArtifactCleanupJobKind, pageSize).Scan(ctx, &candidates)
		if err != nil {
			return fmt.Errorf("list terminal staged cleanup deliveries: %w", err)
		}
		for _, candidate := range candidates {
			if err := repository.RecoverInterruptedSourceAnalysisArtifactCleanup(ctx, candidate.ID, candidate.Attempt, *candidate.RiverJobID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			after = candidate.ID
		}
		if len(candidates) < pageSize {
			return nil
		}
	}
}
