package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// RecoverInterruptedSourceScan resolves one scan operation whose River delivery
// is gone. It reports whether the generation of that operation was already
// applied to its root: the apply is deliberately not atomic with the operation
// transition, so a process that stopped between the two leaves the operation
// active while the receipt already identifies the applied generation. Such
// an operation is only finished, never applied again.
//
// The private candidates of an operation that was not applied are dropped in the
// same transaction, so an orphaned scan leaves nothing to apply later and the
// previous inventory stays exactly as the last successful scan left it. Recovery
// never writes a location, so no outcome can change the inventory.
//
// Recovery reads the immutable root selector without a lock, then locks the root
// before the operation, matching scan apply and delivery admission. It fences
// that unlocked read after both locks are held so a newer delivery is untouched.
func (repository *SetupManagerRepository) RecoverInterruptedSourceScan(ctx context.Context, operationID uuid.UUID) (bool, error) {
	applied := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		captured := new(Operation)
		if err := tx.NewSelect().Model(captured).Where("id = ?", operationID).Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("recover source scan: operation %s does not exist", operationID)
			}
			return fmt.Errorf("recover source scan: read the operation: %w", err)
		}
		if captured.Kind != sourceScanOperationKind || captured.State != "queued" && captured.State != "running" {
			return fmt.Errorf("recover source scan: operation is not an active source scan")
		}
		snapshot, err := decodeSourceScanSnapshot(captured.InputSnapshot)
		if err != nil {
			return fmt.Errorf("recover source scan: operation has an invalid immutable snapshot")
		}
		rootID := snapshot.SourceRootID
		if captured.TargetSourceRootID != nil && *captured.TargetSourceRootID != rootID {
			return fmt.Errorf("recover source scan: root target does not match its immutable snapshot")
		}
		root := new(SourceRoot)
		rootErr := tx.NewRaw("SELECT * FROM source_root WHERE id = ? FOR UPDATE", rootID).Scan(ctx, root)
		if rootErr != nil && rootErr != sql.ErrNoRows {
			return fmt.Errorf("recover source scan: lock the source root: %w", rootErr)
		}
		operation := new(Operation)
		if err := tx.NewRaw("SELECT * FROM operation WHERE id = ? FOR UPDATE", operationID).Scan(ctx, operation); err != nil {
			return fmt.Errorf("recover source scan: lock operation: %w", err)
		}
		if !scanOperationMatchesCapture(captured, operation, rootID) {
			return fmt.Errorf("recover source scan: operation changed while acquiring the source root lock")
		}
		if rootErr == sql.ErrNoRows {
			// A deleted root takes its selector with it. Candidates still belong to
			// this fenced operation and must not outlive its recovery.
			return deleteSourceScanCandidates(ctx, tx, operationID)
		}
		// The apply commits before the operation settles. Recognize that durable
		// marker before considering the snapshot generation or deleting candidates.
		if err := readSourceScanApply(ctx, tx, root, operationID); err != nil {
			return err
		}
		applied = root.ScanAlreadyApplied
		if applied {
			return nil
		}
		return deleteSourceScanCandidates(ctx, tx, operationID)
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// FinishRecoveredSourceScanWithMatchingReconcileEvent atomically settles an
// already-applied scan or restores a missing never-started delivery. A true
// result means the recovery owned and handled this command.
func (repository *SetupManagerRepository) FinishRecoveredSourceScanWithMatchingReconcileEvent(ctx context.Context, operationID uuid.UUID, expectedAttempt int, stage string) (bool, error) {
	return repository.finishRecoveredSourceScan(ctx, operationID, expectedAttempt, stage, false, 0)
}

// RecoverTerminalSourceScanHandoffs catches up after subscribing to committed
// River terminal notifications. It never redoes a traversal.
func (repository *SetupManagerRepository) RecoverTerminalSourceScanHandoffs(ctx context.Context) error {
	if _, ok := repository.riverInserter.(RiverBatchInserter); !ok {
		return fmt.Errorf("recover terminal scan handoffs: River batch client is required")
	}
	var after uuid.UUID
	for {
		var candidates []struct {
			ID      uuid.UUID `bun:"id,type:uuid"`
			Attempt int       `bun:"attempt"`
		}
		if err := repository.db.NewRaw(`SELECT scan.id,scan.attempt
			FROM operation scan LEFT JOIN river_job job ON job.id=scan.river_job_id
			WHERE scan.kind='scan_source' AND scan.state IN ('queued','running')
			  AND (job.id IS NULL OR job.state IN ('completed','discarded','cancelled'))
			  AND scan.id>?
			ORDER BY scan.id LIMIT 64`, after).Scan(ctx, &candidates); err != nil {
			return fmt.Errorf("list terminal scan handoffs: %w", err)
		}
		if len(candidates) == 0 {
			return nil
		}
		for _, candidate := range candidates {
			if _, err := repository.finishRecoveredSourceScan(ctx, candidate.ID, candidate.Attempt, "succeeded", true, 0); err != nil {
				return fmt.Errorf("recover terminal scan handoff %s: %w", candidate.ID, err)
			}
			after = candidate.ID
		}
	}
}

// RecoverTerminalSourceScanJob resumes the exact scan registered for a
// committed terminal job. Newer deliveries of the same operation are fenced.
func (repository *SetupManagerRepository) RecoverTerminalSourceScanJob(ctx context.Context, jobID int64) error {
	var scan struct {
		ID      uuid.UUID `bun:"id"`
		Attempt int       `bun:"attempt"`
	}
	err := repository.db.NewRaw(`SELECT id,attempt FROM operation
		WHERE river_job_id=? AND kind='scan_source' AND state IN ('queued','running')`, jobID).Scan(ctx, &scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find scan for terminal job %d: %w", jobID, err)
	}
	_, err = repository.finishRecoveredSourceScan(ctx, scan.ID, scan.Attempt, "succeeded", true, jobID)
	return err
}

func (repository *SetupManagerRepository) finishRecoveredSourceScan(
	ctx context.Context, operationID uuid.UUID, expectedAttempt int, stage string, terminalOnly bool, expectedJobID int64,
) (bool, error) {
	if operationID == uuid.Nil || expectedAttempt < 1 || stage == "" {
		return false, fmt.Errorf("finish recovered source scan: valid operation identity, attempt, and stage are required")
	}
	finished := false
	analysis, _ := repository.riverInserter.(RiverBatchInserter)
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if analysis != nil {
			if err := lockSourceAnalysisAdmissionEnvironment(ctx, tx); err != nil {
				return fmt.Errorf("finish recovered source scan: %w", err)
			}
		}
		captured := new(Operation)
		if err := tx.NewSelect().Model(captured).Where("id = ?", operationID).Scan(ctx); err != nil {
			if terminalOnly && errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("finish recovered source scan: read operation: %w", err)
		}
		if captured.Kind != sourceScanOperationKind || captured.Attempt != expectedAttempt || captured.State != "queued" && captured.State != "running" {
			if terminalOnly {
				return nil
			}
			return fmt.Errorf("finish recovered source scan: operation is no longer the active expected attempt")
		}
		snapshot, err := decodeSourceScanSnapshot(captured.InputSnapshot)
		if err != nil || captured.TargetSourceRootID != nil && *captured.TargetSourceRootID != snapshot.SourceRootID {
			return fmt.Errorf("finish recovered source scan: immutable source root does not match the operation")
		}
		root := new(SourceRoot)
		rootErr := tx.NewRaw("SELECT * FROM source_root WHERE id = ? FOR UPDATE", snapshot.SourceRootID).Scan(ctx, root)
		if rootErr != nil && (!terminalOnly || !errors.Is(rootErr, sql.ErrNoRows)) {
			return fmt.Errorf("finish recovered source scan: lock source root: %w", rootErr)
		}
		operation := new(Operation)
		if err := tx.NewRaw("SELECT * FROM operation WHERE id = ? FOR UPDATE", operationID).Scan(ctx, operation); err != nil {
			return fmt.Errorf("finish recovered source scan: lock operation: %w", err)
		}
		if !scanOperationMatchesCapture(captured, operation, snapshot.SourceRootID) || operation.Attempt != expectedAttempt {
			if terminalOnly {
				return nil
			}
			return fmt.Errorf("finish recovered source scan: operation changed while acquiring the source root lock")
		}
		if terminalOnly && expectedJobID > 0 && (operation.RiverJobID == nil || *operation.RiverJobID != expectedJobID) {
			return nil
		}
		terminal, missing, err := sourceScanDeliveryStatus(ctx, tx, operation)
		if err != nil {
			return err
		}
		if terminalOnly && !terminal {
			return nil
		}
		if rootErr == nil {
			if err := readSourceScanApply(ctx, tx, root, operationID); err != nil {
				return err
			}
		}
		applied := root.ScanAlreadyApplied && operation.SafeError == nil
		if !applied && missing && rootErr == nil && operation.State == "queued" && operation.StartedAt == nil &&
			operation.TargetSourceRootID != nil && repository.riverInserter != nil {
			if err := deleteSourceScanCandidates(ctx, tx, operationID); err != nil {
				return err
			}
			delivery, err := retrySourceScanDelivery(ctx, tx, repository.riverInserter, operation, SourceScanJobArgs{OperationID: operationID}, nil)
			if err != nil {
				return err
			}
			if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET attempt=attempt+1,river_job_id=?,updated_at=now() WHERE id=?`),
				delivery, operationID).Exec(ctx); err != nil {
				return fmt.Errorf("restore missing queued scan delivery: %w", err)
			}
			finished = true
			return nil
		}
		if !applied {
			if err := deleteSourceScanCandidates(ctx, tx, operationID); err != nil {
				return fmt.Errorf("finish recovered source scan: delete unapplied candidates: %w", err)
			}
			if !terminalOnly {
				return nil
			}
		}
		if _, err := tx.NewRaw(`DELETE FROM operation_tool_read_hold WHERE operation_id=?`, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("finish recovered source scan: release tool holds: %w", err)
		}
		operation.ToolsReadRequired = false
		if applied {
			operation.State, operation.Stage, operation.SafeError = "succeeded", stage, nil
		} else {
			operation.State, operation.Stage = "failed", "recovered"
			if operation.SafeError == nil {
				safeError := "Source scan was interrupted before completion. Retry the scan."
				operation.SafeError = &safeError
			}
		}
		operation.FinishedAt = ptrTime(time.Now().UTC())
		operation.UpdatedAt = time.Now().UTC()
		operation.TargetWorkID = nil
		operation.TargetStep = nil
		operation.TargetSourceRootID = nil
		operation.TargetSourceLocationID = nil
		operation.RerunTarget = false
		if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "updated_at", "target_work_id", "target_step", "target_source_root_id", "target_source_location_id", "tools_read_required", "rerun_target").WherePK()); err != nil {
			return fmt.Errorf("finish recovered source scan: settle operation: %w", err)
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, operationID); err != nil {
			return fmt.Errorf("finish recovered source scan: %w", err)
		}
		if applied {
			if err := insertSourceScanMatchingHandoff(ctx, tx, operation, repository.riverInserter); err != nil {
				return fmt.Errorf("finish recovered source scan: persist matching reconciliation event: %w", err)
			}
		}
		if analysis != nil && applied {
			if err := enqueueEnumeratedSourceAnalysis(ctx, tx, root.ID, operation.ID, analysis); err != nil {
				return fmt.Errorf("finish recovered source scan: %w", err)
			}
		}
		if err := enqueueSourceAnalysisRootWake(ctx, tx, snapshot.SourceRootID, repository.riverInserter); err != nil {
			return fmt.Errorf("finish recovered source scan: %w", err)
		}
		if err := recordScanPipelineScanFinished(ctx, tx, operation); err != nil {
			return err
		}
		finished = true
		return nil
	})
	return finished, err
}

func sourceScanDeliveryStatus(ctx context.Context, tx bun.Tx, scan *Operation) (terminal, missing bool, err error) {
	if scan.RiverJobID == nil {
		return true, true, nil
	}
	var state string
	var owned bool
	err = tx.NewRaw(`SELECT state,kind=? AND args=jsonb_build_object('operation_id',?::text)
		FROM river_job WHERE id=? FOR UPDATE`, SourceScanJobKind, scan.ID, *scan.RiverJobID).Scan(ctx, &state, &owned)
	if errors.Is(err, sql.ErrNoRows) {
		return true, true, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("read scan handoff River state: %w", err)
	}
	return owned && (state == "completed" || state == "discarded" || state == "cancelled"), false, nil
}
