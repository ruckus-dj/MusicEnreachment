package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	managedtools "github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/uptrace/bun"
)

// StartNormalizedSourceAnalysisDelivery atomically fences a queued River
// delivery, captures the root mode once per execution, and takes the
// installation holds used by this attempt.
func (repository *SourceInventoryRepository) StartNormalizedSourceAnalysisDelivery(
	ctx context.Context,
	operationID uuid.UUID,
	delivery SourceAnalysisOperationDelivery,
	platformGOOS, platformGOARCH string,
) (*Operation, []SourceAnalysisToolSelection, string, error) {
	if operationID == uuid.Nil || delivery.Attempt < 1 || delivery.JobID < 1 {
		return nil, nil, "", fmt.Errorf("start source analysis delivery: valid delivery identity is required")
	}
	var started *Operation
	var selections []SourceAnalysisToolSelection
	var processingMode string
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("start source analysis delivery: lock output admission gate: %w", err)
		}
		operation := new(Operation)
		if err := tx.NewRaw(`SELECT * FROM operation WHERE id=?`, operationID).Scan(ctx, operation); err != nil {
			return fmt.Errorf("start source analysis delivery: read operation: %w", err)
		}
		if operation.Kind != "analyze_source" || operation.State != "queued" || operation.Attempt != delivery.Attempt || operation.RiverJobID == nil || *operation.RiverJobID != delivery.JobID || operation.TargetSourceRootID == nil {
			return fmt.Errorf("start source analysis delivery: %w", ErrSourceAnalysisStale)
		}
		var invalidated bool
		if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM operation_source_work_hold hold
				JOIN source_analysis_work work ON work.id=hold.work_id
				WHERE hold.operation_id=? AND work.invalidated_at IS NOT NULL
			)`, operationID).Scan(ctx, &invalidated); err != nil {
			return fmt.Errorf("start source analysis delivery: check invalidated work: %w", err)
		}
		if invalidated {
			return fmt.Errorf("start source analysis delivery: %w", ErrSourceAnalysisStale)
		}
		var steps []string
		if err := tx.NewRaw(`SELECT step FROM source_analysis_step WHERE execution_operation_id=? AND execution_operation_attempt=? AND execution_job_id=? AND state='queued' ORDER BY step`, operationID, delivery.Attempt, delivery.JobID).Scan(ctx, &steps); err != nil {
			return fmt.Errorf("start source analysis delivery: read queued steps: %w", err)
		}
		needsProbe, needsFingerprint := false, false
		for _, step := range steps {
			needsProbe = needsProbe || step == string(SourceStepProbe)
			needsFingerprint = needsFingerprint || step == string(SourceStepFingerprint)
		}
		packageKinds := make([]string, 0, 2)
		if needsProbe {
			packageKinds = append(packageKinds, "ffmpeg")
		}
		if needsFingerprint {
			packageKinds = append(packageKinds, "fpcalc")
		}
		if len(packageKinds) > 0 {
			if err := lockToolsMoveReaders(ctx, tx); err != nil {
				return fmt.Errorf("start source analysis delivery: lock tools-root readers: %w", err)
			}
			moving, err := activeToolsMoveExists(ctx, tx)
			if err != nil {
				return fmt.Errorf("start source analysis delivery: check tools-root move: %w", err)
			}
			if moving {
				return fmt.Errorf("start source analysis delivery: %w", ErrToolsRootMoveActive)
			}
			if err := lockPackageSelections(ctx, tx, packageKinds); err != nil {
				return fmt.Errorf("start source analysis delivery: lock selected packages: %w", err)
			}
		}
		resolved, err := configuredSourceAnalysisTools(ctx, tx, sourceAnalysisToolRequirements{
			probe: needsProbe, fingerprint: needsFingerprint,
			strict: operation.SourceAnalysisMode == SourceAnalysisModeSingleStep,
			goos:   platformGOOS, goarch: platformGOARCH,
		})
		if err != nil {
			return err
		}
		selections = resolved
		root := new(SourceRoot)
		// Freeze the root configuration without serializing starts for
		// separate works. Location, work and operation locks fence claims.
		if err := tx.NewRaw(`SELECT * FROM source_root WHERE id=? FOR SHARE`, *operation.TargetSourceRootID).Scan(ctx, root); err != nil {
			return fmt.Errorf("start source analysis delivery: lock source root: %w", err)
		}
		if root.Stale() || root.InventoryPath == nil || *root.InventoryPath != root.ConfiguredPath {
			cause := ErrSourceAnalysisStale
			if root.InventoryPath != nil {
				cause = changedSourcePath(ctx, "configured_path", *root.InventoryPath, root.ConfiguredPath)
			}
			return fmt.Errorf("start source analysis delivery: %w", cause)
		}
		type heldWork struct {
			WorkID     uuid.UUID `bun:"work_id,type:uuid"`
			LocationID uuid.UUID `bun:"location_id,type:uuid"`
		}
		var works []heldWork
		if err := tx.NewRaw(`SELECT DISTINCT w.id AS work_id,w.current_location_id AS location_id FROM source_analysis_step s JOIN source_analysis_work w ON w.id=s.work_id WHERE s.execution_operation_id=? AND s.execution_operation_attempt=? AND s.execution_job_id=? AND s.state='queued' AND w.source_root_id=? AND w.current_location_id IS NOT NULL AND w.current_location_id=w.location_id ORDER BY w.current_location_id`, operationID, delivery.Attempt, delivery.JobID, root.ID).Scan(ctx, &works); err != nil {
			return fmt.Errorf("start source analysis delivery: read queued work: %w", err)
		}
		var queuedWorkCount int
		if err := tx.NewRaw(`SELECT count(DISTINCT w.id) FROM source_analysis_step s JOIN source_analysis_work w ON w.id=s.work_id
			WHERE s.execution_operation_id=? AND s.execution_operation_attempt=? AND s.execution_job_id=? AND s.state='queued' AND w.source_root_id=?`,
			operationID, delivery.Attempt, delivery.JobID, root.ID).Scan(ctx, &queuedWorkCount); err != nil {
			return fmt.Errorf("start source analysis delivery: count queued work: %w", err)
		}
		if len(works) != queuedWorkCount {
			return fmt.Errorf("start source analysis delivery: %w", ErrSourceAnalysisStale)
		}
		for _, work := range works {
			location := new(SourceLocation)
			if err := tx.NewRaw(`SELECT * FROM source_location WHERE id=? AND source_root_id=? FOR UPDATE`, work.LocationID, root.ID).Scan(ctx, location); err != nil {
				return fmt.Errorf("start source analysis delivery: lock source location: %w", err)
			}
			lockedWork := new(SourceAnalysisWork)
			if err := tx.NewRaw(`SELECT * FROM source_analysis_work WHERE id=? AND source_root_id=? FOR UPDATE`, work.WorkID, root.ID).Scan(ctx, lockedWork); err != nil {
				return fmt.Errorf("start source analysis delivery: lock source work: %w", err)
			}
			var stale error
			switch {
			case lockedWork.InvalidatedAt != nil || lockedWork.CurrentLocationID == nil || *lockedWork.CurrentLocationID != lockedWork.LocationID ||
				*lockedWork.CurrentLocationID != location.ID:
				stale = ErrSourceAnalysisStale
			case lockedWork.ConfiguredPath != root.ConfiguredPath:
				stale = changedSourcePath(ctx, "configured_path", lockedWork.ConfiguredPath, root.ConfiguredPath)
			case lockedWork.InventoryPath != *root.InventoryPath:
				stale = changedSourcePath(ctx, "inventory_path", lockedWork.InventoryPath, *root.InventoryPath)
			case lockedWork.RelativePath != location.RelativePath || !fileversion.Same(lockedWork.SizeBytes, lockedWork.Mtime, location.SizeBytes, location.Mtime):
				stale = staleSourceLocation(ctx, lockedWork.RelativePath, lockedWork.SizeBytes, lockedWork.Mtime, location)
			}
			if stale != nil {
				return fmt.Errorf("start source analysis delivery: %w", stale)
			}
		}
		locked := new(Operation)
		if err := tx.NewRaw(`SELECT * FROM operation WHERE id=? FOR UPDATE`, operationID).Scan(ctx, locked); err != nil {
			return fmt.Errorf("start source analysis delivery: lock operation: %w", err)
		}
		if locked.State != "queued" || locked.Attempt != delivery.Attempt || locked.RiverJobID == nil || *locked.RiverJobID != delivery.JobID {
			return fmt.Errorf("start source analysis delivery: %w", ErrSourceAnalysisStale)
		}
		if _, err := ValidateSourceAnalysisOperationContract(locked); err != nil {
			return fmt.Errorf("start source analysis delivery: %w", err)
		}
		// A snoozed delivery keeps its execution identity and any staged
		// artifact. Root mode changes apply only to new executions.
		processingMode = root.ProcessingMode
		for _, work := range works {
			if _, err := tx.NewRaw(`INSERT INTO source_analysis_work_execution
				(work_id, operation_id, operation_attempt, job_id, processing_mode)
				VALUES (?, ?, ?, ?, ?) ON CONFLICT (work_id, operation_id, operation_attempt, job_id) DO NOTHING`,
				work.WorkID, operationID, delivery.Attempt, delivery.JobID, root.ProcessingMode).Exec(ctx); err != nil {
				return fmt.Errorf("start source analysis delivery: record work execution identity: %w", err)
			}
			if err := tx.NewRaw(`SELECT processing_mode FROM source_analysis_work_execution
				WHERE work_id=? AND operation_id=? AND operation_attempt=? AND job_id=?`,
				work.WorkID, operationID, delivery.Attempt, delivery.JobID).Scan(ctx, &processingMode); err != nil {
				return fmt.Errorf("start source analysis delivery: verify work execution identity: %w", err)
			}
		}
		if _, err := tx.NewRaw(`DELETE FROM operation_tool_read_hold WHERE operation_id=?`, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("start source analysis delivery: replace installation holds: %w", err)
		}
		for _, selection := range selections {
			if _, err := tx.NewRaw(`INSERT INTO operation_tool_read_hold(operation_id,installation_id) VALUES (?,?) ON CONFLICT DO NOTHING`, operationID, selection.InstallationID).Exec(ctx); err != nil {
				return fmt.Errorf("start source analysis delivery: hold installation: %w", err)
			}
		}
		toolsReadRequired := len(selections) > 0
		if err := tx.NewRaw(operationWriteModelReturningSQL(`UPDATE operation SET state='running',stage='probing',tools_read_required=?,started_at=now(),updated_at=now() WHERE id=? AND state='queued' AND attempt=? AND river_job_id=?`), toolsReadRequired, operationID, delivery.Attempt, delivery.JobID).Scan(ctx, locked); err != nil {
			return fmt.Errorf("start source analysis delivery: transition operation: %w", err)
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, operationID); err != nil {
			return fmt.Errorf("start source analysis delivery: %w", err)
		}
		started = locked
		return nil
	})
	if err != nil {
		return nil, nil, "", err
	}
	return started, selections, processingMode, nil
}

type sourceAnalysisToolRequirements struct {
	probe, fingerprint, strict bool
	goos, goarch               string
}

// Read Setup's recorded selection and provenance without executing any tools.
// A missing selection in a batch must not prevent unrelated file steps.
func configuredSourceAnalysisTools(
	ctx context.Context, tx bun.Tx, requirements sourceAnalysisToolRequirements,
) ([]SourceAnalysisToolSelection, error) {
	unavailable := func(kind string) error {
		return fmt.Errorf("start source analysis delivery: current %s installation is unavailable", kind)
	}
	selected := make([]SourceAnalysisToolSelection, 0, 2)
	for _, tool := range []struct {
		needed                    bool
		kind, setting, executable string
	}{
		{needed: requirements.probe, kind: "ffmpeg", setting: "active_ffmpeg_installation_id", executable: "ffprobe"},
		{needed: requirements.fingerprint, kind: "fpcalc", setting: "active_fpcalc_installation_id", executable: "fpcalc"},
	} {
		if !tool.needed {
			continue
		}
		var rawID string
		err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`, tool.setting).Scan(ctx, &rawID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("start source analysis delivery: read current %s selection: %w", tool.kind, err)
		}
		id, parseErr := uuid.Parse(rawID)
		if parseErr != nil || id == uuid.Nil {
			if requirements.strict {
				return nil, unavailable(tool.kind)
			}
			continue
		}
		selected = append(selected, SourceAnalysisToolSelection{
			PackageKind: tool.kind, InstallationID: id, Executable: tool.executable,
		})
	}
	sort.Slice(selected, func(i, j int) bool {
		return selected[i].InstallationID.String() < selected[j].InstallationID.String()
	})
	resolved := make([]SourceAnalysisToolSelection, 0, len(selected))
	for _, selection := range selected {
		var installation ToolInstallation
		err := tx.NewSelect().Model(&installation).Where("id=?", selection.InstallationID).For("SHARE").Scan(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("start source analysis delivery: read current %s installation: %w", selection.PackageKind, err)
		}
		usable := err == nil && installation.PackageKind == selection.PackageKind && installation.State == "ready" &&
			installation.PlatformGOOS == requirements.goos && installation.PlatformGOARCH == requirements.goarch &&
			installation.VerifiedAt != nil && installation.Version != ""
		var versions map[string]string
		if !usable || json.Unmarshal(installation.ExecutableVerificationOutput, &versions) != nil {
			if requirements.strict {
				return nil, unavailable(selection.PackageKind)
			}
			continue
		}
		banner, ok := managedtools.VerifiedExecutableVersion(
			versions, managedtools.PackageKind(selection.PackageKind), selection.Executable, installation.PlatformGOOS,
		)
		if !ok {
			if requirements.strict {
				return nil, unavailable(selection.PackageKind)
			}
			continue
		}
		selection.RelativePath = installation.RelativePath
		selection.Version = installation.Version
		selection.VersionBanner = banner
		resolved = append(resolved, selection)
	}
	return resolved, nil
}
