package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/uptrace/bun"
)

// SourceAnalysisDeliveryStepsComplete recognizes a delivery whose selected steps
// committed before its terminal settlement failed. Only results produced by
// this operation qualify; pending, in-flight, and foreign results do not.
func (repository *SourceInventoryRepository) SourceAnalysisDeliveryStepsComplete(ctx context.Context, operationID uuid.UUID, delivery SourceAnalysisOperationDelivery) (bool, error) {
	operation := new(Operation)
	if err := repository.db.NewRaw(`SELECT * FROM operation WHERE id=?`, operationID).Scan(ctx, operation); err != nil {
		return false, fmt.Errorf("check source analysis delivery completion: %w", err)
	}
	if operation.Attempt != delivery.Attempt || operation.RiverJobID == nil || *operation.RiverJobID != delivery.JobID {
		return false, fmt.Errorf("check source analysis delivery completion: %w", ErrSourceAnalysisStale)
	}
	if operation.State != "running" {
		return false, nil
	}
	snapshot, err := ValidateSourceAnalysisOperationContract(operation)
	if err != nil {
		return false, err
	}
	selected := snapshot.SelectedSteps
	if snapshot.TargetStep != nil && snapshot.TargetWorkID != nil {
		selected = []SourceAnalysisStepSelection{{WorkID: *snapshot.TargetWorkID, Step: SourceStepName(*snapshot.TargetStep)}}
	}
	if len(selected) == 0 {
		return false, nil
	}
	for _, selection := range selected {
		var complete bool
		if err := repository.db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM source_analysis_step
			WHERE work_id=? AND step=? AND state='succeeded' AND last_operation_id=?
			  AND execution_operation_id IS NULL AND execution_operation_attempt IS NULL AND execution_job_id IS NULL
		)`, selection.WorkID, selection.Step, operationID).Scan(ctx, &complete); err != nil {
			return false, fmt.Errorf("check source analysis delivery step: %w", err)
		}
		if !complete {
			return false, nil
		}
	}
	return true, nil
}

// RecoverNormalizedSourceAnalysisDelivery returns only the exact orphaned
// delivery to pending work. A stale worker cannot clear fences or holds for a
// retry that has already installed a newer attempt/job identity.
func (repository *SourceInventoryRepository) RecoverNormalizedSourceAnalysisDelivery(
	ctx context.Context,
	operationID uuid.UUID,
	delivery SourceAnalysisOperationDelivery,
	safeError string,
) error {
	if operationID == uuid.Nil || delivery.Attempt < 1 || delivery.JobID < 1 || safeError == "" {
		return fmt.Errorf("recover source analysis delivery: valid operation, delivery, and safe error are required")
	}
	captured := new(Operation)
	if err := repository.db.NewRaw(`SELECT * FROM operation WHERE id=?`, operationID).Scan(ctx, captured); err != nil {
		return fmt.Errorf("recover source analysis delivery: read operation: %w", err)
	}
	if captured.Attempt != delivery.Attempt || captured.RiverJobID == nil || *captured.RiverJobID != delivery.JobID {
		return fmt.Errorf("recover source analysis delivery: %w", ErrSourceAnalysisStale)
	}
	return recoverInterruptedNormalizedSourceAnalysis(ctx, repository.db, captured, delivery, safeError, true, repository.riverInserter)
}

func recoverInterruptedNormalizedSourceAnalysis(
	ctx context.Context,
	db bun.IDB,
	captured *Operation,
	delivery SourceAnalysisOperationDelivery,
	safeError string,
	strictFence bool,
	client RiverInserter,
) error {
	operationID := captured.ID
	type heldWork struct {
		WorkID     uuid.UUID `bun:"work_id,type:uuid"`
		LocationID uuid.UUID `bun:"location_id,type:uuid"`
		RootID     uuid.UUID `bun:"source_root_id,type:uuid"`
	}
	var held []heldWork
	if err := db.NewRaw(`SELECT h.work_id,w.location_id,w.source_root_id FROM operation_source_work_hold h
		JOIN source_analysis_work w ON w.id=h.work_id WHERE h.operation_id=? ORDER BY h.work_id`, operationID).Scan(ctx, &held); err != nil {
		return fmt.Errorf("recover source analysis: read held work: %w", err)
	}
	// Inspect only a verified owner's path and never hold transaction locks
	// while opening it. Ordinary recovery keeps the original pending intent.
	unavailable, err := variantOwnerUnavailable(ctx, db, operationID)
	if err != nil {
		return err
	}
	var diagnostic sourceAnalysisTerminalDiagnostic
	err = db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("recover source analysis: lock output admission gate: %w", err)
		}
		if unavailable {
			if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
				return err
			}
		}
		rootIDs := make(map[uuid.UUID]struct{}, len(held)+1)
		if captured.TargetSourceRootID != nil {
			rootIDs[*captured.TargetSourceRootID] = struct{}{}
		}
		for _, work := range held {
			rootIDs[work.RootID] = struct{}{}
		}
		orderedRoots := make([]uuid.UUID, 0, len(rootIDs))
		for id := range rootIDs {
			orderedRoots = append(orderedRoots, id)
		}
		sort.Slice(orderedRoots, func(i, j int) bool { return strings.Compare(orderedRoots[i].String(), orderedRoots[j].String()) < 0 })
		for _, id := range orderedRoots {
			root := new(SourceRoot)
			if err := tx.NewRaw(`SELECT * FROM source_root WHERE id=? FOR SHARE`, id).Scan(ctx, root); err != nil && err != sql.ErrNoRows {
				return fmt.Errorf("recover source analysis: lock source root: %w", err)
			}
		}
		type heldLocation struct {
			RootID     uuid.UUID
			LocationID uuid.UUID
		}
		locations := make([]heldLocation, 0, len(held))
		for _, work := range held {
			locations = append(locations, heldLocation{RootID: work.RootID, LocationID: work.LocationID})
		}
		sort.Slice(locations, func(i, j int) bool {
			if locations[i].RootID != locations[j].RootID {
				return strings.Compare(locations[i].RootID.String(), locations[j].RootID.String()) < 0
			}
			return strings.Compare(locations[i].LocationID.String(), locations[j].LocationID.String()) < 0
		})
		for _, held := range locations {
			location := new(SourceLocation)
			if err := tx.NewRaw(`SELECT * FROM source_location WHERE id=? AND source_root_id=? FOR UPDATE`, held.LocationID, held.RootID).Scan(ctx, location); err != nil && err != sql.ErrNoRows {
				return fmt.Errorf("recover source analysis: lock held location: %w", err)
			}
		}
		for _, work := range held {
			row := new(SourceAnalysisWork)
			if err := tx.NewRaw(`SELECT * FROM source_analysis_work WHERE id=? FOR UPDATE`, work.WorkID).Scan(ctx, row); err != nil && err != sql.ErrNoRows {
				return fmt.Errorf("recover source analysis: lock held work: %w", err)
			}
		}
		operation := new(Operation)
		if err := tx.NewRaw(`SELECT * FROM operation WHERE id=? FOR UPDATE`, operationID).Scan(ctx, operation); err != nil {
			return fmt.Errorf("recover source analysis: lock operation: %w", err)
		}
		if operation.Attempt != delivery.Attempt || operation.RiverJobID == nil || *operation.RiverJobID != delivery.JobID ||
			operation.Kind != captured.Kind || operation.SourceAnalysisMode != captured.SourceAnalysisMode ||
			!sameOptionalUUID(operation.TargetSourceRootID, captured.TargetSourceRootID) ||
			!sameOptionalUUID(operation.TargetSourceLocationID, captured.TargetSourceLocationID) ||
			!sameOptionalUUID(operation.TargetWorkID, captured.TargetWorkID) ||
			!sameOptionalString(operation.TargetStep, captured.TargetStep) || operation.RerunTarget != captured.RerunTarget {
			if strictFence {
				return fmt.Errorf("recover source analysis delivery: %w", ErrSourceAnalysisStale)
			}
			return nil
		}
		if operation.State == "succeeded" || operation.State == "failed" {
			return nil
		}
		if operation.SourceAnalysisMode == "" || (operation.State != "queued" && operation.State != "running") {
			return fmt.Errorf("recover source analysis: operation is not active normalized analysis")
		}
		var live bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM river_job WHERE id=? AND state IN ('available','pending','retryable','scheduled'))`, *operation.RiverJobID).Scan(ctx, &live); err != nil {
			return fmt.Errorf("recover source analysis: check River delivery: %w", err)
		}
		if live {
			return nil
		}
		var artifactWorkIDs []uuid.UUID
		if err := tx.NewRaw(`SELECT work_id FROM source_analysis_work_artifact_binding
			WHERE borrower_operation_id=? AND borrower_operation_attempt=? AND borrower_job_id=?`,
			operationID, delivery.Attempt, delivery.JobID).Scan(ctx, &artifactWorkIDs); err != nil {
			return fmt.Errorf("recover source analysis: list delivery artifact bindings: %w", err)
		}
		var invalidated bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation_source_work_hold hold
			JOIN source_analysis_work work ON work.id=hold.work_id
			WHERE hold.operation_id=? AND work.invalidated_at IS NOT NULL)`, operationID).Scan(ctx, &invalidated); err != nil {
			return fmt.Errorf("recover source analysis: check invalidated work: %w", err)
		}
		if !strictFence && !invalidated && client != nil && operation.State == "queued" && operation.StartedAt == nil && len(artifactWorkIDs) == 0 {
			restored, err := restoreMissingQueuedAnalysisDelivery(ctx, tx, operation, client)
			if err != nil || restored {
				return err
			}
		}
		if !invalidated && unavailable && len(held) == 1 {
			// The delivery and its root, location and immutable work are now
			// locked. Recheck that the observed path still names this owner.
			var current bool
			work := held[0]
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM source_analysis_work w
				JOIN source_root r ON r.id=w.source_root_id
				JOIN source_location l ON l.id=w.current_location_id
				JOIN media_variant v ON v.source_sha256=l.media_variant_id
				JOIN media_variant_analysis a ON a.source_sha256=v.source_sha256 AND a.owner_work_id=w.id
				WHERE w.id=? AND w.location_id=? AND w.current_location_id=w.location_id AND w.invalidated_at IS NULL
				AND r.configured_path=w.configured_path AND r.inventory_path=w.inventory_path
				AND l.relative_path=w.relative_path AND l.size_bytes=w.size_bytes AND l.mtime=w.mtime
				AND a.operation_id=? AND a.operation_attempt=? AND a.job_id=?)`,
				work.WorkID, work.LocationID, operationID, delivery.Attempt, delivery.JobID).Scan(ctx, &current); err != nil {
				return err
			}
			if current {
				if err := invalidateCurrentSourceAnalysisWork(ctx, tx, work.WorkID, work.LocationID); err != nil {
					return err
				}
				invalidated = true
			}
		}
		if invalidated {
			if err := resumeVerifiedCopy(ctx, tx, operationID, client); err != nil {
				return err
			}
		}
		stepState, stepSafeError, operationSafeError := "pending", (*string)(nil), safeError
		operationStage := "recovered"
		if invalidated {
			stepState = "failed"
			operationSafeError = sourceAnalysisChangedSafeError
			stepSafeError = &operationSafeError
			operationStage = "source_changed"
		}
		if _, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `UPDATE source_analysis_step SET state=?,safe_error=?,skip_reason=NULL,
			execution_operation_id=NULL,execution_operation_attempt=NULL,execution_job_id=NULL,last_operation_id=?,updated_at=now()
			WHERE execution_operation_id=? AND execution_operation_attempt=? AND execution_job_id=? AND state IN ('queued','running')`,
			stepState, stepSafeError, operationID, operationID, operation.Attempt, *operation.RiverJobID).Exec(ctx); err != nil {
			return fmt.Errorf("recover source analysis: reset interrupted steps: %w", err)
		}
		if err := failPendingAfterOperationSHA(ctx, tx, operationID); err != nil {
			return err
		}
		if err := settleScanPipelineAnalysisOperation(ctx, tx, operationID); err != nil {
			return err
		}
		if err := releaseSourceAnalysisArtifactBindings(ctx, tx, operationID, delivery); err != nil {
			return fmt.Errorf("recover source analysis: release artifact bindings: %w", err)
		}
		if err := makeCompletedSourceAnalysisArtifactsCleanupEligible(ctx, tx, artifactWorkIDs); err != nil {
			return fmt.Errorf("recover source analysis: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM operation_source_work_hold WHERE operation_id=?`, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("recover source analysis: release work holds: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM operation_tool_read_hold WHERE operation_id=?`, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("recover source analysis: release tool holds: %w", err)
		}
		if client != nil {
			if err := ResumeSourceAnalysisArtifactCleanupTx(ctx, tx, artifactWorkIDs, client); err != nil {
				return fmt.Errorf("recover source analysis: %w", err)
			}
		}
		now := time.Now().UTC()
		operation.State = "failed"
		operation.Stage = operationStage
		operation.SafeError = &operationSafeError
		operation.TargetWorkID = nil
		operation.TargetStep = nil
		operation.TargetSourceRootID = nil
		operation.TargetSourceLocationID = nil
		operation.ToolsReadRequired = false
		operation.RerunTarget = false
		operation.FinishedAt = &now
		operation.UpdatedAt = now
		if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column(
			"state", "stage", "safe_error", "target_work_id", "target_step", "target_source_root_id", "target_source_location_id", "tools_read_required", "rerun_target", "finished_at", "updated_at",
		).WherePK()); err != nil {
			return fmt.Errorf("recover source analysis: mark operation recovered: %w", err)
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, operationID); err != nil {
			return fmt.Errorf("recover source analysis: %w", err)
		}
		if strictFence {
			diagnostic.facts = delivery.Failure
			if invalidated {
				diagnostic.facts = sourceAnalysisChangedDiagnostic(diagnostic.facts)
			}
			if err := diagnostic.write(ctx, tx.Tx, operationID, delivery); err != nil {
				return err
			}
		}
		if invalidated {
			return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
		}
		if !strictFence && captured.TargetSourceRootID != nil {
			return enqueueSourceAnalysisRootWake(ctx, tx, *captured.TargetSourceRootID, client)
		}
		return nil
	})
	if err == nil {
		diagnostic.report(ctx)
	}
	return err
}

// Restore only a vanished, never-started delivery. The caller already owns
// the root, work and operation locks; holds and the selected steps belong to
// the same command and remain in place when its fence is rebound.
func restoreMissingQueuedAnalysisDelivery(ctx context.Context, tx bun.Tx, operation *Operation, client RiverInserter) (bool, error) {
	var hasDeliveryOrEvidence bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM river_job WHERE id=?)
		OR EXISTS(SELECT 1 FROM source_analysis_work_execution WHERE operation_id=? AND operation_attempt=? AND job_id=?)
		OR EXISTS(SELECT 1 FROM source_analysis_step WHERE execution_operation_id=? AND state <> 'queued')`,
		operation.RiverJobID, operation.ID, operation.Attempt, operation.RiverJobID, operation.ID).Scan(ctx, &hasDeliveryOrEvidence); err != nil {
		return false, fmt.Errorf("check queued analysis delivery and execution evidence: %w", err)
	}
	if hasDeliveryOrEvidence {
		return false, nil
	}
	jobID, err := insertReplacementSourceAnalysisDelivery(ctx, tx, client, operation.ID)
	if err != nil {
		return false, err
	}
	if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET attempt=attempt+1,river_job_id=?,updated_at=now() WHERE id=?`),
		jobID, operation.ID).Exec(ctx); err != nil {
		return false, fmt.Errorf("rebind analysis operation: %w", err)
	}
	updated, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `UPDATE source_analysis_step SET execution_operation_attempt=?, execution_job_id=?,updated_at=now()
		WHERE execution_operation_id=? AND execution_operation_attempt=? AND execution_job_id=? AND state='queued'`,
		operation.Attempt+1, jobID, operation.ID, operation.Attempt, operation.RiverJobID).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("rebind analysis step fences: %w", err)
	}
	count, err := updated.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read rebound analysis step count: %w", err)
	}
	if count == 0 {
		return false, fmt.Errorf("missing queued analysis delivery did not own any steps")
	}
	if _, err := ValidateSourceAnalysisOperationContract(operation); err != nil {
		return false, fmt.Errorf("rebind analysis operation: %w", err)
	}
	if err := validateSourceAnalysisOwnership(ctx, tx, operation.ID); err != nil {
		return false, fmt.Errorf("rebind analysis operation: %w", err)
	}
	return true, nil
}

func insertReplacementSourceAnalysisDelivery(ctx context.Context, tx bun.Tx, client RiverInserter, operationID uuid.UUID) (int64, error) {
	result, err := client.InsertTx(ctx, tx.Tx, SourceAnalysisJobArgs{OperationID: operationID}, &river.InsertOpts{Queue: SourceAnalysisQueue})
	if err != nil {
		return 0, fmt.Errorf("insert replacement analysis delivery: %w", err)
	}
	if result == nil || result.Job == nil || result.Job.ID < 1 || string(result.Job.State) != "available" {
		return 0, fmt.Errorf("replacement analysis delivery is not available")
	}
	return result.Job.ID, nil
}

// A changed stamp or absent path permits another verified copy to continue.
// Unrelated IO failures do not establish that the owner disappeared.
func variantOwnerUnavailable(ctx context.Context, db bun.IDB, operationID uuid.UUID) (bool, error) {
	var work SourceAnalysisWork
	err := db.NewRaw(`SELECT w.* FROM operation_source_work_hold h
		JOIN source_analysis_work w ON w.id=h.work_id
		JOIN source_root r ON r.id=w.source_root_id
		JOIN media_variant_analysis a ON a.owner_work_id=w.id AND a.operation_id=h.operation_id
		WHERE h.operation_id=? AND w.invalidated_at IS NULL AND w.current_location_id=w.location_id
		AND r.configured_path=w.configured_path AND r.inventory_path=w.inventory_path
		AND EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.work_id=w.id AND s.step<>'sha256'
			AND s.execution_operation_id=h.operation_id AND s.state IN ('queued','running'))`, operationID).Scan(ctx, &work)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read variant owner for recovery: %w", err)
	}
	root, err := sourcefs.NewOpener().OpenRoot(ctx, work.InventoryPath)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist), ctx.Err()
	}
	defer func() { _ = root.Close() }()
	file, err := sourcefs.OpenRegularAt(ctx, root, work.RelativePath)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist), ctx.Err()
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat(ctx)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist), ctx.Err()
	}
	return !fileversion.Same(info.Size(), info.ModTime(), work.SizeBytes, work.Mtime), nil
}
