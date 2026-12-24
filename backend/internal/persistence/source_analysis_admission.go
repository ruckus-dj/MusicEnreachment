package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	managedtools "github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/uptrace/bun"
)

// CreateNormalizedSourceAnalysisOperationAndEnqueue admits one normalized
// operation atomically with its River job, work/tool holds, and queued step
// execution triples. The location identifies the file and the work ID is its
// input version. The locked work and its unique hold prevent duplicate
// admission without blocking a successor work version.
func (repository *SourceInventoryRepository) CreateNormalizedSourceAnalysisOperationAndEnqueue(
	ctx context.Context,
	operation *Operation,
	client RiverInserter,
	args river.JobArgs,
	options *river.InsertOpts,
) error {
	if client == nil {
		return fmt.Errorf("admit source analysis: River client is required")
	}
	snapshot, err := ValidateSourceAnalysisOperationContract(operation)
	if err != nil {
		return fmt.Errorf("admit source analysis: %w", err)
	}
	// Tool identities exist only for this transaction. Durable snapshots keep
	// explicit work/step intent; active tool selections are transient admission
	// metadata and are re-resolved for each delivery.
	snapshot.Tools = append([]SourceAnalysisToolSelection(nil), operation.SourceAnalysisTools...)
	snapshot.ToolsReadRequired = operation.ToolsReadRequired
	cacheOnly := false
	snapshot.CacheOnlyReuse = &cacheOnly
	if operation.State != "queued" || operation.TargetSourceRootID == nil || *operation.TargetSourceRootID == uuid.Nil || operation.Attempt < 0 {
		return fmt.Errorf("admit source analysis: queued operation and source root are required")
	}
	if snapshot.Mode == SourceAnalysisModeBatch && operation.TargetSourceLocationID != nil {
		return fmt.Errorf("admit source analysis: batch operation cannot target one location")
	}
	if snapshot.Mode == SourceAnalysisModeSingleStep && (operation.TargetSourceLocationID == nil || operation.TargetWorkID == nil) {
		return fmt.Errorf("admit source analysis: single-step operation must target its exact work location")
	}
	workIDs := append([]uuid.UUID(nil), snapshot.WorkIDs...)
	sort.Slice(workIDs, func(i, j int) bool { return strings.Compare(workIDs[i].String(), workIDs[j].String()) < 0 })
	ordinaryBatch := snapshot.Mode == SourceAnalysisModeBatch && snapshot.RetryFailedOperationID == nil
	retrying := snapshot.RetryFailedOperationID != nil && *snapshot.RetryFailedOperationID == operation.ID
	admit := func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceAnalysisAdmissionEnvironment(ctx, tx); err != nil {
			return fmt.Errorf("admit source analysis: %w", err)
		}
		// Ordinary pending batches already use only the root/work/step
		// reservation protocol. Narrow the former wide fence on the other paths.
		if !ordinaryBatch {
			if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
				return fmt.Errorf("admit source analysis: lock source mutation scope: %w", err)
			}
		}
		if snapshot.ToolsReadRequired {
			if err := lockToolsMoveReaders(ctx, tx); err != nil {
				return fmt.Errorf("admit source analysis: lock tools-root readers: %w", err)
			}
			moving, err := activeToolsMoveExists(ctx, tx)
			if err != nil {
				return fmt.Errorf("admit source analysis: check tools-root move: %w", err)
			}
			if moving {
				return fmt.Errorf("admit source analysis: %w", ErrToolsRootMoveActive)
			}
			packageKinds := make([]string, 0, len(snapshot.Tools))
			for _, tool := range snapshot.Tools {
				packageKinds = append(packageKinds, tool.PackageKind)
			}
			if err := lockPackageSelections(ctx, tx, packageKinds); err != nil {
				return fmt.Errorf("admit source analysis: lock selected packages: %w", err)
			}
		}
		root := new(SourceRoot)
		if err := tx.NewRaw(`SELECT * FROM source_root WHERE id=? FOR SHARE`, *operation.TargetSourceRootID).Scan(ctx, root); err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("admit source analysis: source root disappeared: %w", ErrSourceAnalysisStale)
			}
			return fmt.Errorf("admit source analysis: lock source root: %w", err)
		}
		activeKind, active, err := activeSourceRootMutationExists(ctx, tx, root.ID)
		if err != nil {
			return fmt.Errorf("admit source analysis: check active source-root operation: %w", err)
		}
		if active {
			return fmt.Errorf("admit source analysis: %w", sourceRootActiveOperationError(activeKind))
		}
		if snapshot.ToolsReadRequired {
			moving, err := activeToolsMoveExists(ctx, tx)
			if err != nil {
				return fmt.Errorf("admit source analysis: recheck tools-root move: %w", err)
			}
			if moving {
				return fmt.Errorf("admit source analysis: %w", ErrToolsRootMoveActive)
			}
		}
		if root.Stale() || root.InventoryPath == nil || *root.InventoryPath != root.ConfiguredPath {
			return fmt.Errorf("admit source analysis: %w", ErrSourceAnalysisStale)
		}
		type selectedStep struct {
			WorkID          uuid.UUID       `bun:"work_id,type:uuid"`
			LocationID      uuid.UUID       `bun:"-"`
			Step            string          `bun:"step"`
			State           string          `bun:"state"`
			LastOperationID *uuid.UUID      `bun:"last_operation_id,type:uuid,nullzero"`
			InputSnapshot   json.RawMessage `bun:"input_snapshot,type:jsonb,nullzero"`
			ProposedInput   json.RawMessage `bun:"-"`
		}
		selected := make([]selectedStep, 0)
		needsProbe, needsFingerprint := false, false
		type selectedWork struct{ ID, LocationID uuid.UUID }
		selectedWorks := make([]selectedWork, 0, len(workIDs))
		for _, workID := range workIDs {
			var locationID uuid.UUID
			if err := tx.NewRaw(`SELECT current_location_id FROM source_analysis_work WHERE id=? AND source_root_id=? AND current_location_id IS NOT NULL AND current_location_id=location_id`, workID, root.ID).Scan(ctx, &locationID); err != nil {
				return fmt.Errorf("admit source analysis: read selected location: %w", ErrSourceAnalysisStale)
			}
			selectedWorks = append(selectedWorks, selectedWork{ID: workID, LocationID: locationID})
		}
		orderedLocations := append([]selectedWork(nil), selectedWorks...)
		sort.Slice(orderedLocations, func(i, j int) bool {
			return strings.Compare(orderedLocations[i].LocationID.String(), orderedLocations[j].LocationID.String()) < 0
		})
		for _, item := range orderedLocations {
			location := new(SourceLocation)
			if err := tx.NewRaw(`SELECT * FROM source_location WHERE id=? AND source_root_id=? FOR UPDATE`, item.LocationID, root.ID).Scan(ctx, location); err != nil {
				return fmt.Errorf("admit source analysis: lock selected location: %w", ErrSourceAnalysisStale)
			}
		}
		for _, item := range selectedWorks {
			var cleanupOwned bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM source_cleanup_owner WHERE work_id=? OR source_location_id=?)`, item.ID, item.LocationID).Scan(ctx, &cleanupOwned); err != nil {
				return fmt.Errorf("admit source analysis: check cleanup owner: %w", err)
			}
			if cleanupOwned {
				return fmt.Errorf("admit source analysis: %w", ErrSourceCleanupOwned)
			}
		}
		for _, item := range selectedWorks {
			location := new(SourceLocation)
			if err := tx.NewRaw(`SELECT * FROM source_location WHERE id=? AND source_root_id=?`, item.LocationID, root.ID).Scan(ctx, location); err != nil {
				return fmt.Errorf("admit source analysis: read locked selected location: %w", ErrSourceAnalysisStale)
			}
			work := new(SourceAnalysisWork)
			if err := tx.NewRaw(`SELECT * FROM source_analysis_work WHERE id=? AND source_root_id=? FOR UPDATE`, item.ID, root.ID).Scan(ctx, work); err != nil {
				return fmt.Errorf("admit source analysis: lock selected work %s: %w", item.ID, ErrSourceAnalysisStale)
			}
			var activeHold bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM operation_source_work_hold h
				JOIN operation o ON o.id=h.operation_id
				WHERE h.work_id=? AND o.state IN ('queued','running'))`, item.ID).Scan(ctx, &activeHold); err != nil {
				return fmt.Errorf("admit source analysis: check active work hold: %w", err)
			}
			if activeHold {
				return fmt.Errorf("admit source analysis: %w", ErrSourceRootActiveAnalysis)
			}
			if work.InvalidatedAt != nil || work.CurrentLocationID == nil || *work.CurrentLocationID != work.LocationID || *work.CurrentLocationID != location.ID || work.ConfiguredPath != root.ConfiguredPath || work.InventoryPath != *root.InventoryPath ||
				location.RelativePath != work.RelativePath ||
				!fileversion.Same(location.SizeBytes, location.Mtime, work.SizeBytes, work.Mtime) {
				return fmt.Errorf("admit source analysis: %w", ErrSourceAnalysisStale)
			}
			query := tx.NewSelect().Model((*SourceAnalysisStep)(nil)).Column("work_id", "step", "state", "last_operation_id", "input_snapshot").Where("work_id = ?", item.ID).Order("step ASC")
			if snapshot.Mode == SourceAnalysisModeSingleStep {
				query.Where("step = ?", *snapshot.TargetStep)
			} else if snapshot.SelectedSteps != nil {
				requestedSteps := make([]string, 0)
				for _, selection := range snapshot.SelectedSteps {
					if selection.WorkID == item.ID {
						requestedSteps = append(requestedSteps, string(selection.Step))
					}
				}
				query.Where("step IN (?)", bun.List(requestedSteps))
			} else {
				query.Where("state = 'pending'")
			}
			var rows []selectedStep
			if err := query.Scan(ctx, &rows); err != nil {
				return fmt.Errorf("admit source analysis: select work steps: %w", err)
			}
			if len(rows) == 0 {
				return fmt.Errorf("admit source analysis: selected work has no claimable steps")
			}
			if snapshot.Mode == SourceAnalysisModeBatch && snapshot.SelectedSteps != nil {
				requestedCount := 0
				for _, selection := range snapshot.SelectedSteps {
					if selection.WorkID == item.ID {
						requestedCount++
					}
				}
				if len(rows) != requestedCount {
					if snapshot.RetryFailedOperationID != nil {
						return fmt.Errorf("admit source analysis: every selected retry step must still be failed by the original operation")
					}
					return fmt.Errorf("admit source analysis: every selected step must still be pending")
				}
				for _, row := range rows {
					if snapshot.RetryFailedOperationID != nil {
						if row.State != "failed" || row.LastOperationID == nil || *row.LastOperationID != *snapshot.RetryFailedOperationID {
							return fmt.Errorf("admit source analysis: every selected retry step must still be failed by the original operation")
						}
						continue
					}
					if row.State != "pending" {
						return fmt.Errorf("admit source analysis: every selected step must still be pending")
					}
				}
			}
			selectsSHA := false
			for _, row := range rows {
				if row.Step == string(SourceStepSHA256) {
					selectsSHA = true
					break
				}
			}
			if !selectsSHA {
				var ready bool
				if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM source_analysis_step
					WHERE work_id=? AND step='sha256' AND state='succeeded' AND success_sha_variant_id IS NOT NULL)`, item.ID).Scan(ctx, &ready); err != nil {
					return fmt.Errorf("admit source analysis: check SHA-256: %w", err)
				}
				if !ready {
					return fmt.Errorf("admit source analysis: SHA-256 required: %w", ErrSourceAnalysisStale)
				}
			}
			for _, row := range rows {
				hasRetainedInput := len(row.InputSnapshot) != 0 && string(row.InputSnapshot) != "null"
				if ordinaryBatch && hasRetainedInput {
					return fmt.Errorf("admit source analysis: selected step now requires retained recovery: %w", ErrSourceAnalysisStale)
				}
				if snapshot.Mode == SourceAnalysisModeSingleStep {
					if *snapshot.RerunTarget {
						if row.Step != string(SourceStepFingerprint) || row.State != "succeeded" &&
							(row.State != "pending" || len(row.InputSnapshot) == 0) {
							return fmt.Errorf("admit source analysis: explicit rerun requires the selected successful or recovered fingerprint intent")
						}
					} else if row.State != "failed" && (row.State != "pending" || len(row.InputSnapshot) == 0 || string(row.InputSnapshot) == "null") {
						return fmt.Errorf("admit source analysis: single-step retry requires the exact failed step")
					}
					if !*snapshot.RerunTarget && snapshot.RetryFailedOperationID != nil &&
						(row.State != "failed" || row.LastOperationID == nil || *row.LastOperationID != *snapshot.RetryFailedOperationID) {
						return fmt.Errorf("admit source analysis: single-step retry must still be failed by the original operation")
					}
				}
				projected, err := ProjectSourceAnalysisStepSnapshot(snapshot, work.ID, SourceStepName(row.Step))
				if err != nil {
					return fmt.Errorf("admit source analysis: project %s step input: %w", row.Step, err)
				}
				row.ProposedInput = projected
				row.LocationID = location.ID
				if row.State == "pending" && hasRetainedInput {
					if !sameSourceAnalysisStepInput(row.InputSnapshot, projected, *work, row.Step) {
						return fmt.Errorf("admit source analysis: pending step intent differs from its admitted input")
					}
				}
				if snapshot.Mode == SourceAnalysisModeSingleStep && *snapshot.RerunTarget && row.State == "pending" && !sameSourceAnalysisStepInput(row.InputSnapshot, projected, *work, row.Step) {
					return fmt.Errorf("admit source analysis: recovered fingerprint intent does not match")
				}
				needsProbe = needsProbe || row.Step == string(SourceStepProbe)
				needsFingerprint = needsFingerprint || row.Step == string(SourceStepFingerprint)
				selected = append(selected, row)
			}
			if *snapshot.CacheOnlyReuse {
				for _, row := range rows {
					if row.Step != string(SourceStepProbe) && row.Step != string(SourceStepFingerprint) {
						continue
					}
					version := snapshot.CacheOnlyFPCalcVersion
					if row.Step == string(SourceStepProbe) {
						version = snapshot.CacheOnlyFFProbeVersion
					}
					if version == "" {
						return fmt.Errorf("admit source analysis: cache-only selected tool version is required")
					}
					var digest []byte
					if err := tx.NewRaw(`SELECT v.source_sha256 FROM source_analysis_step s JOIN media_variant v ON v.source_sha256=s.success_sha_variant_id WHERE s.work_id=? AND s.step='sha256' AND s.state='succeeded' AND s.success_sha_variant_id IS NOT NULL`, item.ID).Scan(ctx, &digest); err != nil || len(digest) != 32 {
						return fmt.Errorf("admit source analysis: cache-only reuse requires the selected current SHA-256 result")
					}
					var cached bool
					if row.Step == string(SourceStepProbe) {
						if err := tx.NewRaw(`SELECT EXISTS(
							SELECT 1 FROM media_probe_cache cache
							JOIN media_probe_result result ON result.id=cache.result_id
								AND result.ffprobe_version=cache.ffprobe_version
								AND result.analysis_policy_version=cache.analysis_policy_version
							WHERE cache.source_sha256=? AND cache.ffprobe_version_sha256=sha256(convert_to(?, 'UTF8'))
								AND cache.ffprobe_version=? AND cache.analysis_policy_version=?
								AND result.size_bytes=? AND result.audio_stream_count IS NOT NULL
						)`, digest, version, version, SourceAnalysisPolicyVersion, work.SizeBytes).Scan(ctx, &cached); err != nil {
							return fmt.Errorf("admit source analysis: check probe cache: %w", err)
						}
					} else if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_fingerprint_result WHERE source_sha256=? AND fpcalc_version=?)`, digest, version).Scan(ctx, &cached); err != nil {
						return fmt.Errorf("admit source analysis: check fingerprint cache: %w", err)
					}
					if !cached {
						return fmt.Errorf("admit source analysis: no cache result matches the selected digest and tool version")
					}
				}
			}
			if snapshot.Mode == SourceAnalysisModeSingleStep && location.ID != *operation.TargetSourceLocationID {
				return fmt.Errorf("admit source analysis: target location does not match the selected work")
			}
		}
		if snapshot.ToolsReadRequired {
			installationIDs := make([]uuid.UUID, 0, len(snapshot.Tools))
			for _, tool := range snapshot.Tools {
				installationIDs = append(installationIDs, tool.InstallationID)
			}
			if err := lockCompatibleInstallations(ctx, tx, installationIDs); err != nil {
				return fmt.Errorf("admit source analysis: lock pinned installations: %w", err)
			}
		}
		var original *Operation
		if retrying {
			original = new(Operation)
			if err := tx.NewRaw(`SELECT * FROM operation WHERE id=? FOR UPDATE`, operation.ID).Scan(ctx, original); err != nil {
				return fmt.Errorf("retry source analysis: lock original: %w", err)
			}
			originalSnapshot, err := ValidateSourceAnalysisOperationContract(original)
			if err != nil || original.State != "failed" || original.RiverJobID == nil || original.Attempt < 1 ||
				original.Attempt != operation.Attempt || operation.RiverJobID == nil || *original.RiverJobID != *operation.RiverJobID ||
				originalSnapshot.Mode != snapshot.Mode || len(originalSnapshot.WorkIDs) != 1 || len(workIDs) != 1 || originalSnapshot.WorkIDs[0] != workIDs[0] {
				return fmt.Errorf("retry source analysis: original operation changed: %w", ErrSourceAnalysisStale)
			}
			for _, row := range selected {
				if originalSnapshot.Mode == SourceAnalysisModeSingleStep {
					if originalSnapshot.TargetWorkID == nil || originalSnapshot.TargetStep == nil || *originalSnapshot.TargetWorkID != row.WorkID || *originalSnapshot.TargetStep != row.Step {
						return fmt.Errorf("retry source analysis: step outside original target: %w", ErrSourceAnalysisStale)
					}
				} else if !selectsSourceAnalysisStep(originalSnapshot.SelectedSteps, row.WorkID, SourceStepName(row.Step)) {
					return fmt.Errorf("retry source analysis: step outside original selection: %w", ErrSourceAnalysisStale)
				}
			}
		}
		for index := range selected {
			var current selectedStep
			if err := tx.NewRaw(`SELECT work_id,step,state,last_operation_id,input_snapshot FROM source_analysis_step WHERE work_id=? AND step=? FOR UPDATE`, selected[index].WorkID, selected[index].Step).Scan(ctx, &current); err != nil {
				return fmt.Errorf("admit source analysis: lock selected step: %w", err)
			}
			if current.State != selected[index].State || !bytes.Equal(current.InputSnapshot, selected[index].InputSnapshot) ||
				!sameOptionalUUID(current.LastOperationID, selected[index].LastOperationID) {
				return fmt.Errorf("admit source analysis: selected step changed during admission")
			}
			if snapshot.RetryFailedOperationID != nil &&
				(current.LastOperationID == nil || *current.LastOperationID != *snapshot.RetryFailedOperationID) {
				return fmt.Errorf("admit source analysis: selected retry step changed during admission")
			}
			current.ProposedInput = selected[index].ProposedInput
			current.LocationID = selected[index].LocationID
			selected[index] = current
		}
		if needsProbe && !hasSourceAnalysisTool(snapshot.Tools, "ffmpeg", "ffprobe") && !*snapshot.CacheOnlyReuse ||
			needsFingerprint && !hasSourceAnalysisTool(snapshot.Tools, "fpcalc", "fpcalc") && !*snapshot.CacheOnlyReuse ||
			!needsProbe && !needsFingerprint && len(snapshot.Tools) != 0 {
			return fmt.Errorf("admit source analysis: pinned executable selection does not match queued steps")
		}
		if snapshot.ToolsReadRequired != (needsProbe || needsFingerprint) && !*snapshot.CacheOnlyReuse {
			return fmt.Errorf("admit source analysis: tools_read_required does not match selected steps")
		}
		if snapshot.ToolsReadRequired {
			if err := validatePinnedInstallations(ctx, tx, snapshot.Tools); err != nil {
				return fmt.Errorf("admit source analysis: %w", err)
			}
		}
		var invalidatedLocations []uuid.UUID
		for _, row := range selected {
			if row.State == "succeeded" {
				// Only the locked work's selection is withdrawn; shared
				// successful result rows and other works remain untouched.
				invalidatedLocations = append(invalidatedLocations, row.LocationID)
			}
		}
		var jobID int64
		if retrying {
			jobID, err = retrySourceAnalysisDelivery(ctx, tx, client, original)
			if err != nil {
				return err
			}
			operation.Attempt = original.Attempt + 1
			operation.RiverJobID = &jobID
			operation.InputSnapshot = original.InputSnapshot
			operation.CreatedAt = original.CreatedAt
			originalSnapshot, err := ValidateSourceAnalysisOperationContract(original)
			if err != nil {
				return err
			}
			operation.RerunTarget = *originalSnapshot.RerunTarget
			if err := tx.NewRaw(operationWriteReturningSQL(`UPDATE operation SET state='queued',stage=?,attempt=?,river_job_id=?,safe_error=NULL,started_at=NULL,finished_at=NULL,
				bytes_completed=0,bytes_total=NULL,target_source_root_id=?,target_source_location_id=?,target_work_id=?,target_step=?,
				tools_read_required=?,rerun_target=?,updated_at=now() WHERE id=?`, "updated_at, id", "updated_at"),
				operation.Stage, operation.Attempt, jobID, operation.TargetSourceRootID, operation.TargetSourceLocationID,
				operation.TargetWorkID, operation.TargetStep, operation.ToolsReadRequired, operation.RerunTarget, operation.ID).Scan(ctx, &operation.UpdatedAt); err != nil {
				return fmt.Errorf("retry source analysis: update operation: %w", err)
			}
		} else {
			job, err := client.InsertTx(ctx, tx.Tx, args, options)
			if err != nil {
				return fmt.Errorf("admit source analysis: insert River job: %w", err)
			}
			jobID = job.Job.ID
			operation.RiverJobID = &jobID
			if operation.Attempt == 0 {
				operation.Attempt = 1
			}
			if err := insertOperation(ctx, tx, operation); err != nil {
				return fmt.Errorf("admit source analysis: insert operation: %w", err)
			}
		}
		holds := make([]sourceAnalysisWorkHold, 0, len(workIDs))
		for _, workID := range workIDs {
			holds = append(holds, sourceAnalysisWorkHold{operationID: operation.ID, workID: workID})
		}
		if err := insertSourceAnalysisWorkHolds(ctx, tx, holds); err != nil {
			return fmt.Errorf("admit source analysis: %w", err)
		}
		seenInstallations := make(map[uuid.UUID]struct{}, len(snapshot.Tools))
		for _, tool := range snapshot.Tools {
			if _, exists := seenInstallations[tool.InstallationID]; exists {
				continue
			}
			seenInstallations[tool.InstallationID] = struct{}{}
			if _, err := tx.NewRaw(`INSERT INTO operation_tool_read_hold(operation_id,installation_id) VALUES (?,?)`, operation.ID, tool.InstallationID).Exec(ctx); err != nil {
				return fmt.Errorf("admit source analysis: hold installation %s: %w", tool.InstallationID, err)
			}
		}
		for _, row := range selected {
			if _, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `UPDATE source_analysis_step SET state='queued',input_snapshot=?::jsonb,safe_error=NULL,skip_reason=NULL,
				execution_operation_id=?,execution_operation_attempt=?,execution_job_id=?,updated_at=now()
				WHERE work_id=? AND step=?`, row.ProposedInput, operation.ID, operation.Attempt, jobID, row.WorkID, row.Step).Exec(ctx); err != nil {
				return fmt.Errorf("admit source analysis: queue %s step: %w", row.Step, err)
			}
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, operation.ID); err != nil {
			return fmt.Errorf("admit source analysis: %w", err)
		}
		// Recovery can readmit a batch's individual step as a single-step
		// delivery. Only open links are rebound; manual retries of terminal
		// steps must never change their original run's outcome.
		if err := bindScanPipelineAnalysis(ctx, tx, operation.ID); err != nil {
			return err
		}
		if len(invalidatedLocations) != 0 {
			if err := invalidateIncomingGroupingForLocations(ctx, tx, invalidatedLocations...); err != nil {
				return fmt.Errorf("admit source analysis: %w", err)
			}
		}
		return nil
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, admit)
}

func retrySourceAnalysisDelivery(ctx context.Context, tx bun.Tx, client RiverInserter, original *Operation) (int64, error) {
	var state string
	var owned bool
	err := tx.NewRaw(`SELECT state,kind=? AND args=jsonb_build_object('operation_id',?::text) FROM river_job WHERE id=? FOR UPDATE`,
		SourceAnalysisJobKind, original.ID, original.RiverJobID).Scan(ctx, &state, &owned)
	if errors.Is(err, sql.ErrNoRows) {
		return insertReplacementSourceAnalysisDelivery(ctx, tx, client, original.ID)
	}
	if err != nil {
		return 0, fmt.Errorf("retry source analysis: lock original River job: %w", err)
	}
	if !owned || (state != "completed" && state != "discarded" && state != "cancelled") {
		return 0, fmt.Errorf("retry source analysis: original River delivery is not terminal: %w", ErrSourceAnalysisStale)
	}
	retrier, ok := client.(RiverRetrier)
	if !ok {
		return 0, fmt.Errorf("retry source analysis: transactional River retry is unavailable")
	}
	job, err := retrier.JobRetryTx(ctx, tx.Tx, *original.RiverJobID)
	if err != nil {
		return 0, fmt.Errorf("retry source analysis: rearm River job: %w", err)
	}
	if job == nil || job.ID != *original.RiverJobID || string(job.State) != "available" {
		return 0, fmt.Errorf("retry source analysis: River job was not rearmed")
	}
	return job.ID, nil
}

// activeSourceRootMutationExists is called only after locking the source root.
// A scan is root-exclusive; analyses are admitted independently and deduplicated
// by their locked work/step fences.
func activeSourceRootMutationExists(ctx context.Context, tx bun.IDB, rootID uuid.UUID) (string, bool, error) {
	var kind string
	err := tx.NewRaw(`SELECT kind FROM operation
		WHERE target_source_root_id = ? AND kind = 'scan_source'
		AND state IN ('queued', 'running') LIMIT 1`, rootID).Scan(ctx, &kind)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return kind, true, nil
}

func sourceRootActiveOperationError(kind string) error {
	if kind == "scan_source" {
		return ErrSourceRootActiveScan
	}
	return ErrSourceRootActiveAnalysis
}

func validatePinnedInstallations(ctx context.Context, tx bun.Tx, tools []SourceAnalysisToolSelection) error {
	for _, selected := range tools {
		installation := new(ToolInstallation)
		if err := tx.NewRaw(`SELECT * FROM tool_installation WHERE id=?`, selected.InstallationID).Scan(ctx, installation); err != nil {
			return fmt.Errorf("pinned tool installation is unavailable: %w", err)
		}
		if err := validatePinnedSourceAnalysisInstallation(installation, selected); err != nil {
			return err
		}
	}
	return nil
}

func validatePinnedSourceAnalysisInstallation(installation *ToolInstallation, selected SourceAnalysisToolSelection) error {
	if installation.PackageKind != selected.PackageKind || installation.State != "ready" || installation.RelativePath != selected.RelativePath {
		return fmt.Errorf("pinned tool installation metadata changed")
	}
	var versions map[string]string
	if err := json.Unmarshal(installation.ExecutableVerificationOutput, &versions); err != nil {
		return fmt.Errorf("decode verified executable versions: %w", err)
	}
	banner, ok := managedtools.VerifiedExecutableVersion(versions, managedtools.PackageKind(selected.PackageKind), selected.Executable, installation.PlatformGOOS)
	if !ok || banner != selected.VersionBanner || installation.Version == "" || selected.Version != installation.Version {
		return fmt.Errorf("pinned executable version does not match verified installation metadata")
	}
	return nil
}
