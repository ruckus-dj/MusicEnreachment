package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// ReadSourceScanInputs returns the root and SHA policy for the exact current
// delivery from one MVCC snapshot. The filesystem traversal starts after it.
func (repository *SourceInventoryRepository) ReadSourceScanInputs(ctx context.Context, fence SourceScanIdentityFence) (*SourceRoot, bool, error) {
	var root SourceRoot
	var rawSHA256 string
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var current bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM operation WHERE id=? AND kind='scan_source' AND state='running'
			  AND target_source_root_id=? AND attempt=? AND river_job_id=?)`, fence.OperationID,
			fence.RootID, fence.ExpectedAttempt, fence.ExpectedJobID).Scan(ctx, &current); err != nil {
			return err
		}
		if !current {
			return ErrSourceAnalysisStale
		}
		if err := tx.NewSelect().Model(&root).Where("source_root.id=?", fence.RootID).Scan(ctx); err != nil {
			return err
		}
		if err := readSourceScanApply(ctx, tx, &root, fence.OperationID); err != nil || root.ScanAlreadyApplied {
			return err
		}
		return tx.NewRaw(`SELECT COALESCE((SELECT setting_value FROM app_setting WHERE setting_name=?), 'true')`,
			settings.SHA256EnabledKey).Scan(ctx, &rawSHA256)
	})
	if err != nil {
		return nil, false, err
	}
	if root.ScanAlreadyApplied {
		return &root, false, nil
	}
	hash, err := strconv.ParseBool(rawSHA256)
	if err != nil {
		return nil, false, fmt.Errorf("invalid source scan SHA-256 setting")
	}
	return &root, hash, nil
}

// StartSourceScanDelivery marks a scan running only for the River delivery
// currently recorded on the operation. A late delivery is read-only.
func (repository *SourceInventoryRepository) StartSourceScanDelivery(ctx context.Context, operationID uuid.UUID, attempt int, jobID int64) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("start source scan delivery: lock output admission gate: %w", err)
		}
		operation, err := scanDeliveryForUpdate(ctx, tx, operationID, attempt, jobID)
		if err != nil {
			return err
		}
		if operation.State != "queued" && operation.State != "running" {
			return fmt.Errorf("start source scan delivery: %w", ErrSourceAnalysisStale)
		}
		if operation.State == "queued" {
			var startedAt time.Time
			if err := tx.NewRaw("SELECT clock_timestamp()").Scan(ctx, &startedAt); err != nil {
				return fmt.Errorf("start source scan delivery: read database clock: %w", err)
			}
			operation.State = "running"
			operation.StartedAt = ptrTime(startedAt)
			operation.UpdatedAt = startedAt
			if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "started_at", "updated_at").WherePK()); err != nil {
				return fmt.Errorf("start source scan delivery: %w", err)
			}
			if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_run (scan_operation_id, scan_attempt, started_at)
				VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, operationID, attempt, startedAt).Exec(ctx); err != nil {
				return fmt.Errorf("start scan pipeline run: %w", err)
			}
		}
		return nil
	})
}

// SetSourceScanDeliveryStage updates progress only while the delivery identity
// still owns the active attempt.
func (repository *SourceInventoryRepository) SetSourceScanDeliveryStage(ctx context.Context, operationID uuid.UUID, attempt int, jobID int64, stage string) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		operation, err := scanDeliveryForUpdate(ctx, tx, operationID, attempt, jobID)
		if err != nil {
			return err
		}
		if operation.State != "running" {
			return fmt.Errorf("update source scan delivery: %w", ErrSourceAnalysisStale)
		}
		operation.Stage = stage
		operation.UpdatedAt = time.Now().UTC()
		if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("stage", "updated_at").WherePK()); err != nil {
			return fmt.Errorf("update source scan delivery: %w", err)
		}
		return nil
	})
}

// FinishSourceScanDelivery atomically cleans failed-attempt candidates and
// records its terminal state. The attempt/job fence is checked under the same
// operation lock, so an old delivery cannot affect a retry.
func (repository *SourceInventoryRepository) FinishSourceScanDelivery(ctx context.Context, operationID uuid.UUID, attempt int, jobID int64, state, stage, safeError string) error {
	return repository.finishSourceScanDelivery(ctx, operationID, attempt, jobID, state, stage, safeError, nil, nil)
}

// FailSourceScanDelivery commits the observed diagnosis with the failed scan
// and reports it only after the terminal transaction commits.
func (repository *SourceInventoryRepository) FailSourceScanDelivery(
	ctx context.Context, operationID uuid.UUID, attempt int, jobID int64, stage, safeError string, facts deliverydiagnostic.Facts,
) error {
	return repository.finishSourceScanDelivery(ctx, operationID, attempt, jobID, "failed", stage, safeError, nil, &facts)
}

// FinishSourceScanDeliveryWithAnalysis commits a successful scan and the jobs
// for its new work together. The inventory is already published; a failed
// handoff leaves the scan running so the same delivery can retry without walking.
func (repository *SourceInventoryRepository) FinishSourceScanDeliveryWithAnalysis(
	ctx context.Context,
	operationID uuid.UUID,
	attempt int,
	jobID int64,
	stage string,
	client RiverBatchInserter,
) error {
	if client == nil {
		return fmt.Errorf("finish source scan delivery: River batch client is required")
	}
	return repository.finishSourceScanDelivery(ctx, operationID, attempt, jobID, "succeeded", stage, "", client, nil)
}

func (repository *SourceInventoryRepository) finishSourceScanDelivery(
	ctx context.Context,
	operationID uuid.UUID,
	attempt int,
	jobID int64,
	state, stage, safeError string,
	analysis RiverBatchInserter,
	failure *deliverydiagnostic.Facts,
) error {
	if state != "failed" && state != "succeeded" {
		return fmt.Errorf("finish source scan delivery: invalid terminal state")
	}
	if state == "failed" && safeError == "" {
		return fmt.Errorf("finish source scan delivery: a safe error is required")
	}
	var diagnosticSaved bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var rootID uuid.UUID
		if analysis != nil {
			if err := lockSourceAnalysisAdmissionEnvironment(ctx, tx); err != nil {
				return fmt.Errorf("finish source scan delivery: %w", err)
			}
			target, err := operationTargetSourceRoot(ctx, tx, operationID)
			if err != nil {
				return fmt.Errorf("finish source scan delivery: read target root: %w", err)
			}
			if target == nil {
				return fmt.Errorf("finish source scan delivery: %w", ErrSourceAnalysisStale)
			}
			var root SourceRoot
			if err := tx.NewSelect().Model(&root).Where("id=?", *target).For("UPDATE").Scan(ctx); err != nil {
				return fmt.Errorf("finish source scan delivery: lock root: %w", err)
			}
			if err := readSourceScanApply(ctx, tx, &root, operationID); err != nil {
				return err
			}
			if !root.ScanAlreadyApplied || root.Stale() {
				return fmt.Errorf("finish source scan delivery: %w", ErrSourceAnalysisStale)
			}
			rootID = root.ID
		}
		operation, err := scanDeliveryForUpdate(ctx, tx, operationID, attempt, jobID)
		if err != nil {
			return err
		}
		if operation.State != "queued" && operation.State != "running" {
			return fmt.Errorf("finish source scan delivery: %w", ErrSourceAnalysisStale)
		}
		if analysis != nil && (operation.State != "running" || operation.SafeError != nil ||
			operation.TargetSourceRootID == nil || *operation.TargetSourceRootID != rootID) {
			return fmt.Errorf("finish source scan delivery: %w", ErrSourceAnalysisStale)
		}
		if failure != nil {
			owner := OperationDiagnosticOwner{OperationID: operationID, OperationAttempt: attempt}
			diagnosticSaved, err = writeTerminalOperationDiagnosticTx(ctx, tx.Tx, owner, jobID, *failure)
			if err != nil {
				return fmt.Errorf("finish source scan delivery: %w", err)
			}
		}
		if operation.TargetSourceRootID != nil {
			rootID = *operation.TargetSourceRootID
		}
		if state == "failed" {
			if _, err := tx.NewDelete().Model((*SourceScanCandidate)(nil)).Where("operation_id = ?", operationID).Exec(ctx); err != nil {
				return fmt.Errorf("finish source scan delivery: delete candidates: %w", err)
			}
			errorText := safeError
			operation.SafeError = &errorText
		} else {
			operation.SafeError = nil
		}
		if _, err := tx.NewRaw(`DELETE FROM operation_tool_read_hold WHERE operation_id=?`, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("finish source scan delivery: release tool holds: %w", err)
		}
		operation.ToolsReadRequired = false
		operation.State = state
		operation.Stage = stage
		operation.FinishedAt = ptrTime(time.Now().UTC())
		operation.UpdatedAt = time.Now().UTC()
		operation.TargetWorkID = nil
		operation.TargetStep = nil
		operation.TargetSourceRootID = nil
		operation.TargetSourceLocationID = nil
		operation.RerunTarget = false
		if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "updated_at", "target_work_id", "target_step", "target_source_root_id", "target_source_location_id", "tools_read_required", "rerun_target").WherePK()); err != nil {
			return fmt.Errorf("finish source scan delivery: %w", err)
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, operationID); err != nil {
			return fmt.Errorf("finish source scan delivery: %w", err)
		}
		if state == "succeeded" {
			if err := insertSourceScanMatchingHandoff(ctx, tx, operation, repository.riverInserter); err != nil {
				return fmt.Errorf("finish source scan delivery: persist matching reconciliation event: %w", err)
			}
		}
		if analysis != nil {
			if err := enqueueEnumeratedSourceAnalysis(ctx, tx, rootID, operationID, analysis); err != nil {
				return fmt.Errorf("finish source scan delivery: %w", err)
			}
		}
		if err := enqueueSourceAnalysisRootWake(ctx, tx, rootID, repository.riverInserter); err != nil {
			return fmt.Errorf("finish source scan delivery: %w", err)
		}
		return recordScanPipelineScanFinished(ctx, tx, operation)
	})
	if err == nil && failure != nil {
		if diagnosticSaved {
			deliverydiagnostic.ReportCommittedFailure(ctx, *failure)
		} else {
			deliverydiagnostic.ReportFailure(ctx, *failure)
		}
	}
	return err
}

// DeleteSourceScanCandidatesForRootDelivery validates the root captured by a
// traversal before clearing its previous candidates. This is deliberately
// separate from the legacy delivery fence used by the existing scan pipeline.
func (repository *SourceInventoryRepository) DeleteSourceScanCandidatesForRootDelivery(ctx context.Context, operationID, rootID uuid.UUID, configuredPath string, attempt int, jobID int64) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		root := new(SourceRoot)
		if err := tx.NewRaw(`SELECT * FROM source_root WHERE id=? FOR UPDATE`, rootID).Scan(ctx, root); err != nil {
			return fmt.Errorf("delete root-fenced source scan candidates: lock root: %w", err)
		}
		operation, err := scanDeliveryForUpdate(ctx, tx, operationID, attempt, jobID)
		if err != nil {
			return err
		}
		if operation.State != "running" || operation.TargetSourceRootID == nil || *operation.TargetSourceRootID != rootID || root.ConfiguredPath != configuredPath {
			return fmt.Errorf("delete root-fenced source scan candidates: delivery target changed: %w", ErrSourceAnalysisStale)
		}
		if _, err := tx.NewDelete().Model((*SourceScanCandidate)(nil)).Where("operation_id = ?", operationID).Exec(ctx); err != nil {
			return fmt.Errorf("delete root-fenced source scan candidates: %w", err)
		}
		return nil
	})
}

func (repository *SourceInventoryRepository) AppendSourceScanCandidatesForDelivery(ctx context.Context, operationID uuid.UUID, attempt int, jobID int64, batch []SourceScanCandidateInput) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		operation, err := scanDeliveryForUpdate(ctx, tx, operationID, attempt, jobID)
		if err != nil {
			return err
		}
		if operation.State != "running" {
			return fmt.Errorf("append source scan candidates: %w", ErrSourceAnalysisStale)
		}
		if err := storeSourceScanCandidates(ctx, tx, operationID, batch); err != nil {
			return fmt.Errorf("append source scan candidates: %w", err)
		}
		return nil
	})
}

func scanDeliveryForUpdate(ctx context.Context, tx bun.Tx, operationID uuid.UUID, attempt int, jobID int64) (*Operation, error) {
	operation := new(Operation)
	if err := tx.NewRaw(`SELECT * FROM operation WHERE id=? FOR UPDATE`, operationID).Scan(ctx, operation); err != nil {
		return nil, fmt.Errorf("lock source scan delivery: %w", err)
	}
	if operation.Kind != sourceScanOperationKind || operation.Attempt != attempt || operation.RiverJobID == nil || *operation.RiverJobID != jobID {
		return nil, fmt.Errorf("source scan delivery identity changed: %w", ErrSourceAnalysisStale)
	}
	return operation, nil
}

func ptrTime(value time.Time) *time.Time { return &value }

func readSourceScanApply(ctx context.Context, tx bun.Tx, root *SourceRoot, operationID uuid.UUID) error {
	return tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM source_scan_apply_receipt
		WHERE source_root_id=? AND scan_generation=? AND operation_id=?)`, root.ID, root.ScanGeneration, operationID).Scan(ctx, &root.ScanAlreadyApplied)
}

func recordSourceScanApply(ctx context.Context, db bun.IDB, rootID uuid.UUID, generation int64, operationID uuid.UUID) error {
	_, err := db.NewRaw(`INSERT INTO source_scan_apply_receipt(source_root_id,scan_generation,operation_id) VALUES(?,?,?)
		ON CONFLICT(source_root_id) DO UPDATE SET scan_generation=excluded.scan_generation,operation_id=excluded.operation_id`, rootID, generation, operationID).Exec(ctx)
	return err
}
