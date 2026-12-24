package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

type sourceAnalysisRecoveryAdmission struct {
	operation *Operation
	workID    uuid.UUID
	steps     []enumeratedQueuedSourceAnalysisStep
}

// CreateNormalizedSourceAnalysisOperationsAndEnqueue admits ordinary pending
// work from one root in bounded transactions. Every work version keeps its own
// operation and River job. A busy or stale selection is skipped; an insertion
// failure rolls back the current batch, not any already committed batches.
func (repository *SourceInventoryRepository) CreateNormalizedSourceAnalysisOperationsAndEnqueue(
	ctx context.Context,
	operations []*Operation,
	client RiverBatchInserter,
) ([]*Operation, error) {
	if client == nil {
		return nil, fmt.Errorf("admit source analysis batch: River client is required")
	}
	if len(operations) == 0 {
		return nil, nil
	}
	rootID, prepared, err := prepareSourceAnalysisRecovery(operations)
	if err != nil {
		return nil, err
	}
	admitted := make([]*Operation, 0, len(prepared))
	for batch := range slices.Chunk(prepared, enumeratedSourceAnalysisBatchSize) {
		var committed []*Operation
		err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
			var err error
			committed, err = admitSourceAnalysisRecoveryBatch(ctx, tx, rootID, batch, client)
			return err
		})
		if err != nil {
			return admitted, err
		}
		admitted = append(admitted, committed...)
	}
	return admitted, nil
}

func prepareSourceAnalysisRecovery(operations []*Operation) (uuid.UUID, []sourceAnalysisRecoveryAdmission, error) {
	var rootID uuid.UUID
	prepared := make([]sourceAnalysisRecoveryAdmission, 0, len(operations))
	seen := make(map[uuid.UUID]bool, len(operations))
	for _, operation := range operations {
		snapshot, err := ValidateSourceAnalysisOperationContract(operation)
		if err != nil {
			return uuid.Nil, nil, fmt.Errorf("admit source analysis batch: %w", err)
		}
		if operation.ID == uuid.Nil || operation.State != "queued" || operation.Attempt < 0 ||
			operation.TargetSourceRootID == nil || *operation.TargetSourceRootID == uuid.Nil ||
			operation.TargetSourceLocationID != nil || snapshot.Mode != SourceAnalysisModeBatch ||
			snapshot.RetryFailedOperationID != nil {
			return uuid.Nil, nil, fmt.Errorf("admit source analysis batch: expected queued ordinary analysis for one root")
		}
		if rootID == uuid.Nil {
			rootID = *operation.TargetSourceRootID
		} else if rootID != *operation.TargetSourceRootID {
			return uuid.Nil, nil, fmt.Errorf("admit source analysis batch: operations must belong to the same root")
		}
		workID := snapshot.WorkIDs[0]
		if seen[workID] {
			return uuid.Nil, nil, fmt.Errorf("admit source analysis batch: duplicate work identity %s", workID)
		}
		seen[workID] = true
		admission := sourceAnalysisRecoveryAdmission{operation: operation, workID: workID}
		needsProbe, needsFingerprint := false, false
		for _, selection := range snapshot.SelectedSteps {
			input, err := ProjectSourceAnalysisStepSnapshot(snapshot, workID, selection.Step)
			if err != nil {
				return uuid.Nil, nil, fmt.Errorf("admit source analysis batch: project step input: %w", err)
			}
			needsProbe = needsProbe || selection.Step == SourceStepProbe
			needsFingerprint = needsFingerprint || selection.Step == SourceStepFingerprint
			admission.steps = append(admission.steps, enumeratedQueuedSourceAnalysisStep{
				WorkID: workID, Step: selection.Step, OperationID: operation.ID, Input: input,
			})
		}
		tools := operation.SourceAnalysisTools
		if operation.ToolsReadRequired != (needsProbe || needsFingerprint) ||
			needsProbe && !hasSourceAnalysisTool(tools, "ffmpeg", "ffprobe") ||
			needsFingerprint && !hasSourceAnalysisTool(tools, "fpcalc", "fpcalc") ||
			!operation.ToolsReadRequired && len(tools) != 0 {
			return uuid.Nil, nil, fmt.Errorf("admit source analysis batch: pinned executables do not match selected steps")
		}
		prepared = append(prepared, admission)
	}
	return rootID, prepared, nil
}

func admitSourceAnalysisRecoveryBatch(ctx context.Context, tx bun.Tx, rootID uuid.UUID, batch []sourceAnalysisRecoveryAdmission, client RiverBatchInserter) ([]*Operation, error) {
	if err := lockSourceAnalysisAdmissionEnvironment(ctx, tx); err != nil {
		return nil, fmt.Errorf("admit source analysis batch: %w", err)
	}
	var packages []string
	for _, entry := range batch {
		for _, tool := range entry.operation.SourceAnalysisTools {
			packages = append(packages, tool.PackageKind)
		}
	}
	if len(packages) != 0 {
		if err := lockToolsMoveReaders(ctx, tx); err != nil {
			return nil, fmt.Errorf("admit source analysis batch: lock tools-root readers: %w", err)
		}
		if err := lockPackageSelections(ctx, tx, packages); err != nil {
			return nil, fmt.Errorf("admit source analysis batch: lock selected packages: %w", err)
		}
	}
	var root SourceRoot
	if err := tx.NewSelect().Model(&root).Where("id=?", rootID).For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("admit source analysis batch: lock source root: %w", err)
	}
	if root.Stale() || root.InventoryPath == nil || *root.InventoryPath != root.ConfiguredPath {
		return nil, nil
	}
	_, scanning, err := activeSourceRootMutationExists(ctx, tx, rootID)
	if err != nil {
		return nil, fmt.Errorf("admit source analysis batch: check active scan: %w", err)
	}
	if scanning {
		return nil, nil
	}
	if len(packages) != 0 {
		moving, err := activeToolsMoveExists(ctx, tx)
		if err != nil {
			return nil, fmt.Errorf("admit source analysis batch: check tools-root move: %w", err)
		}
		if moving {
			batch = slices.DeleteFunc(slices.Clone(batch), func(entry sourceAnalysisRecoveryAdmission) bool {
				return entry.operation.ToolsReadRequired
			})
		}
	}
	ready, err := recheckSourceAnalysisRecovery(ctx, tx, root, batch)
	if err != nil || len(ready) == 0 {
		return nil, err
	}
	return writeSourceAnalysisRecoveryBatch(ctx, tx, ready, client)
}

// The root lock fences inventory, step admissions and cleanup ownership, just
// as in scan completion. The final step UPDATE also checks pending intent.
func recheckSourceAnalysisRecovery(ctx context.Context, tx bun.Tx, root SourceRoot, batch []sourceAnalysisRecoveryAdmission) ([]sourceAnalysisRecoveryAdmission, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	workIDs := make([]uuid.UUID, 0, len(batch))
	toolIDs := make(map[uuid.UUID]bool)
	for _, entry := range batch {
		workIDs = append(workIDs, entry.workID)
		for _, tool := range entry.operation.SourceAnalysisTools {
			toolIDs[tool.InstallationID] = true
		}
	}
	var rows []struct {
		WorkID   uuid.UUID
		Step     SourceStepName
		SHAReady bool `bun:"sha_ready"`
	}
	if err := tx.NewRaw(`SELECT source_analysis_work.id AS work_id, step.step,
			EXISTS (SELECT 1 FROM source_analysis_step sha WHERE sha.work_id=step.work_id
				AND sha.step='sha256' AND sha.state='succeeded' AND sha.success_sha_variant_id IS NOT NULL) AS sha_ready
		FROM source_analysis_work
		JOIN source_location location ON location.id=source_analysis_work.current_location_id
		JOIN source_analysis_step step ON step.work_id=source_analysis_work.id
		WHERE source_analysis_work.id IN (?) AND source_analysis_work.source_root_id=?
		  AND source_analysis_work.configured_path=? AND source_analysis_work.inventory_path=?
		  AND source_analysis_work.invalidated_at IS NULL
		  AND location.source_root_id=source_analysis_work.source_root_id
		  AND location.id=source_analysis_work.location_id
		  AND location.relative_path=source_analysis_work.relative_path
		  AND location.size_bytes=source_analysis_work.size_bytes AND location.mtime=source_analysis_work.mtime
		  AND step.state='pending' AND (step.input_snapshot IS NULL OR step.input_snapshot='null'::jsonb)
		  AND `+unreservedSourceAnalysisWork,
		bun.List(workIDs), root.ID, root.ConfiguredPath, *root.InventoryPath).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("admit source analysis batch: recheck pending versions: %w", err)
	}
	pending := make(map[SourceAnalysisStepSelection]bool, len(rows))
	shaReady := make(map[uuid.UUID]bool)
	for _, row := range rows {
		shaReady[row.WorkID] = row.SHAReady
		pending[SourceAnalysisStepSelection{WorkID: row.WorkID, Step: row.Step}] = true
	}
	installations, err := readRecoveryInstallations(ctx, tx, toolIDs)
	if err != nil {
		return nil, err
	}
	ready := make([]sourceAnalysisRecoveryAdmission, 0, len(batch))
	for _, entry := range batch {
		if !shaReady[entry.workID] && !slices.ContainsFunc(entry.steps, func(step enumeratedQueuedSourceAnalysisStep) bool { return step.Step == SourceStepSHA256 }) {
			continue
		}
		if slices.ContainsFunc(entry.steps, func(step enumeratedQueuedSourceAnalysisStep) bool {
			return !pending[SourceAnalysisStepSelection{WorkID: step.WorkID, Step: step.Step}]
		}) || slices.ContainsFunc(entry.operation.SourceAnalysisTools, func(tool SourceAnalysisToolSelection) bool {
			installation, exists := installations[tool.InstallationID]
			return !exists || validatePinnedSourceAnalysisInstallation(&installation, tool) != nil
		}) {
			continue
		}
		ready = append(ready, entry)
	}
	return ready, nil
}

func readRecoveryInstallations(ctx context.Context, tx bun.Tx, ids map[uuid.UUID]bool) (map[uuid.UUID]ToolInstallation, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var selected []uuid.UUID
	for id := range ids {
		selected = append(selected, id)
	}
	var installations []ToolInstallation
	if err := tx.NewSelect().Model(&installations).Where("id IN (?)", bun.List(selected)).
		Order("id").For("SHARE").Scan(ctx); err != nil {
		return nil, fmt.Errorf("admit source analysis batch: lock pinned installations: %w", err)
	}
	byID := make(map[uuid.UUID]ToolInstallation, len(installations))
	for _, installation := range installations {
		byID[installation.ID] = installation
	}
	return byID, nil
}

func writeSourceAnalysisRecoveryBatch(ctx context.Context, tx bun.Tx, batch []sourceAnalysisRecoveryAdmission, client RiverBatchInserter) ([]*Operation, error) {
	params := make([]river.InsertManyParams, 0, len(batch))
	for _, entry := range batch {
		params = append(params, river.InsertManyParams{
			Args: SourceAnalysisJobArgs{OperationID: entry.operation.ID}, InsertOpts: &river.InsertOpts{Queue: SourceAnalysisQueue},
		})
	}
	results, err := client.InsertManyTx(ctx, tx.Tx, params)
	if err != nil {
		return nil, fmt.Errorf("admit source analysis batch: insert River jobs: %w", err)
	}
	if len(results) != len(params) {
		return nil, fmt.Errorf("admit source analysis batch: River returned %d results for %d jobs", len(results), len(params))
	}
	jobByOperation, err := enumeratedSourceAnalysisJobIDs(results)
	if err != nil {
		return nil, err
	}
	operations := make([]*Operation, 0, len(batch))
	operationIDs := make([]uuid.UUID, 0, len(batch))
	holds := make([]sourceAnalysisWorkHold, 0, len(batch))
	var toolValues []string
	var toolArgs []any
	var queued []enumeratedQueuedSourceAnalysisStep
	for _, entry := range batch {
		operation := *entry.operation
		jobID, exists := jobByOperation[operation.ID]
		if !exists {
			return nil, fmt.Errorf("admit source analysis batch: missing River job for operation %s", operation.ID)
		}
		operation.RiverJobID = &jobID
		operation.Attempt = max(operation.Attempt, 1)
		operations = append(operations, &operation)
		operationIDs = append(operationIDs, operation.ID)
		holds = append(holds, sourceAnalysisWorkHold{operationID: operation.ID, workID: entry.workID})
		seen := make(map[uuid.UUID]bool, len(operation.SourceAnalysisTools))
		for _, tool := range operation.SourceAnalysisTools {
			if !seen[tool.InstallationID] {
				seen[tool.InstallationID] = true
				toolValues = append(toolValues, "(?::uuid,?::uuid)")
				toolArgs = append(toolArgs, operation.ID, tool.InstallationID)
			}
		}
		for _, step := range entry.steps {
			step.Attempt, step.JobID = operation.Attempt, jobID
			queued = append(queued, step)
		}
	}
	if _, err := tx.NewInsert().Model(&operations).Exec(ctx); err != nil {
		return nil, fmt.Errorf("admit source analysis batch: insert operations: %w", err)
	}
	if err := notifyInsertedOperations(ctx, tx, operationIDs); err != nil {
		return nil, err
	}
	if err := insertSourceAnalysisWorkHolds(ctx, tx, holds); err != nil {
		return nil, fmt.Errorf("admit source analysis batch: %w", err)
	}
	if len(toolValues) != 0 {
		if _, err := tx.NewRaw(`INSERT INTO operation_tool_read_hold(operation_id,installation_id) VALUES `+strings.Join(toolValues, ","), toolArgs...).Exec(ctx); err != nil {
			return nil, fmt.Errorf("admit source analysis batch: hold installations: %w", err)
		}
	}
	if err := queueEnumeratedSourceAnalysisSteps(ctx, tx, queued); err != nil {
		return nil, err
	}
	if err := validateSourceAnalysisOwnership(ctx, tx, operationIDs...); err != nil {
		return nil, fmt.Errorf("admit source analysis batch: %w", err)
	}
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_analysis link SET operation_id=step.execution_operation_id
		FROM source_analysis_step step WHERE step.execution_operation_id IN (?) AND link.outcome IS NULL
		  AND step.work_id=link.work_id AND step.step=link.step`, bun.List(operationIDs)).Exec(ctx); err != nil {
		return nil, fmt.Errorf("admit source analysis batch: bind scan pipeline links: %w", err)
	}
	return operations, nil
}
