package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

// ApplySourceEnumeration publishes stat-only candidates and creates pending work
// in the same transaction. It is intentionally independent of River admission.
func (repository *SourceInventoryRepository) ApplySourceEnumeration(ctx context.Context, apply SourceEnumerationApply) error {
	if apply.OperationID == uuid.Nil || apply.ExpectedAttempt < 1 || apply.ExpectedJobID < 1 {
		return fmt.Errorf("apply source enumeration: delivery identity is required")
	}
	for _, scope := range apply.Scopes {
		if !validSourceEnumerationScope(scope) {
			return fmt.Errorf("apply source enumeration: invalid unreadable scope")
		}
	}
	if len(apply.Scopes) > 0 && apply.FailureSafeError == "" {
		return fmt.Errorf("apply source enumeration: unreadable scopes require a safe failure reason")
	}
	applyTx := func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("apply source enumeration: lock source mutation compatibility: %w", err)
		}
		rootID, err := operationTargetSourceRoot(ctx, tx, apply.OperationID)
		if err != nil {
			return fmt.Errorf("apply source enumeration: read operation target: %w", err)
		}
		if rootID == nil {
			return fmt.Errorf("apply source enumeration: operation must target a source root")
		}
		root := new(SourceRoot)
		if err := tx.NewRaw(`SELECT * FROM source_root WHERE id=? FOR UPDATE`, *rootID).Scan(ctx, root); err != nil {
			return fmt.Errorf("apply source enumeration: lock root: %w", err)
		}
		operation := new(Operation)
		if err := tx.NewRaw(`SELECT * FROM operation WHERE id=? FOR UPDATE`, apply.OperationID).Scan(ctx, operation); err != nil {
			return fmt.Errorf("apply source enumeration: lock operation: %w", err)
		}
		if operation.Kind != sourceScanOperationKind || operation.State != "running" || operation.TargetSourceRootID == nil || *operation.TargetSourceRootID != root.ID || operation.Attempt != apply.ExpectedAttempt || operation.RiverJobID == nil || *operation.RiverJobID != apply.ExpectedJobID {
			return fmt.Errorf("apply source enumeration: delivery identity changed")
		}
		if err := readSourceScanApply(ctx, tx, root, operation.ID); err != nil || root.ScanAlreadyApplied {
			return err
		}
		if root.ConfiguredPath != apply.ExpectedConfiguredPath {
			deliverydiagnostic.ReportInputDifference(ctx, "configured_path", apply.ExpectedConfiguredPath != "", root.ConfiguredPath != "", true)
			return deliverydiagnostic.WithFacts(fmt.Errorf("apply source enumeration: configured path changed since traversal"),
				deliverydiagnostic.Facts{
					Reason: "inputs_changed", RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs,
				})
		}
		rootUnavailable := false
		for _, scope := range apply.Scopes {
			if scope.Kind == "root" {
				rootUnavailable = true
				break
			}
		}
		candidates, err := loadSourceScanCandidates(ctx, tx, apply.OperationID)
		if err != nil {
			return fmt.Errorf("apply source enumeration: %w", err)
		}
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].RelativePath < candidates[j].RelativePath })
		for i := range candidates {
			candidate := candidates[i]
			if candidate.SizeBytes < 0 || candidate.Mtime.IsZero() || !validSourceEnumerationCandidatePath(candidate.RelativePath) {
				return fmt.Errorf("apply source enumeration: invalid file observation for %q", candidate.RelativePath)
			}
			if i > 0 && candidates[i-1].RelativePath == candidate.RelativePath {
				return fmt.Errorf("apply source enumeration: duplicate candidate path %q", candidate.RelativePath)
			}
		}
		// An unreadable scope means the traversal did not establish a complete
		// inventory. Keep the last published generation and all its locations;
		// only a root-level failure may update availability metadata.
		if len(apply.Scopes) > 0 {
			if rootUnavailable {
				if err := writeUnavailableSourceRoot(ctx, tx, root, SourceEnumerationRootUnavailableReason); err != nil {
					return fmt.Errorf("apply source enumeration: record unavailable root: %w", err)
				}
			}
			failure := apply.FailureSafeError
			operation.SafeError = &failure
			operation.Stage = "traversing"
			operation.UpdatedAt = time.Now().UTC()
			if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("safe_error", "stage", "updated_at").WherePK()); err != nil {
				return fmt.Errorf("apply source enumeration: record incomplete traversal: %w", err)
			}
			return nil
		}
		oldLocations := make([]SourceLocation, 0)
		if err := tx.NewSelect().Model(&oldLocations).Where("source_root_id=?", root.ID).Order("relative_path").For("UPDATE").Scan(ctx); err != nil {
			return fmt.Errorf("apply source enumeration: lock existing locations: %w", err)
		}
		candidateByPath := make(map[string]SourceScanCandidateInput, len(candidates))
		for _, candidate := range candidates {
			candidateByPath[candidate.RelativePath] = candidate
		}
		rootChanged := root.InventoryPath == nil || root.Stale() || root.Status != SourceRootStatusAvailable
		inventoryChanged := rootChanged || len(candidates) != len(oldLocations)
		var missingLocations []SourceLocation
		// Folders track scan progress. Only replaced or removed saved
		// witnesses can invalidate an existing matching target.
		locations := make([]uuid.UUID, 0)
		affected := make(map[string]struct{})
		affect := func(relativePath string) {
			// Valid inventory paths use slash separators, including on Windows.
			affected[relativePath[:strings.LastIndexByte(relativePath, '/')+1]] = struct{}{}
		}
		for _, location := range oldLocations {
			candidate, seen := candidateByPath[location.RelativePath]
			if !seen || rootChanged || !fileversion.Same(candidate.SizeBytes, candidate.Mtime, location.SizeBytes, location.Mtime) {
				inventoryChanged = true
				affect(location.RelativePath)
				locations = append(locations, location.ID)
			}
			if !seen {
				missingLocations = append(missingLocations, location)
			}
		}
		var invalidatedWorkIDs []uuid.UUID
		for _, location := range oldLocations {
			candidate, seen := candidateByPath[location.RelativePath]
			var old SourceAnalysisWork
			err := tx.NewRaw(`SELECT * FROM source_analysis_work WHERE current_location_id=? FOR UPDATE`, location.ID).Scan(ctx, &old)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return fmt.Errorf("apply source enumeration: read old analysis work: %w", err)
			}
			unchanged := seen && !root.Stale() && fileversion.Same(location.SizeBytes, location.Mtime, candidate.SizeBytes, candidate.Mtime) &&
				old.SourceRootID == root.ID && old.ConfiguredPath == root.ConfiguredPath && old.InventoryPath == root.ConfiguredPath &&
				old.RelativePath == candidate.RelativePath && fileversion.Same(old.SizeBytes, old.Mtime, candidate.SizeBytes, candidate.Mtime)
			if unchanged {
				continue
			}
			detached, err := detachChangedSourceAnalysisWork(ctx, tx, old.ID, location.ID)
			if err != nil {
				return fmt.Errorf("apply source enumeration: invalidate changed analysis work: %w", err)
			}
			if detached {
				invalidatedWorkIDs = append(invalidatedWorkIDs, old.ID)
			}
		}

		generation := root.ScanGeneration + 1
		for _, candidate := range candidates {
			var current SourceLocation
			err := tx.NewRaw(`SELECT * FROM source_location WHERE source_root_id=? AND relative_path=? FOR UPDATE`, root.ID, candidate.RelativePath).Scan(ctx, &current)
			isNew := err == sql.ErrNoRows
			if err != nil && !isNew {
				return fmt.Errorf("apply source enumeration: lock candidate location: %w", err)
			}
			unchanged := !isNew && !root.Stale() && fileversion.Same(current.SizeBytes, current.Mtime, candidate.SizeBytes, candidate.Mtime)
			if isNew {
				current = SourceLocation{SourceFile: domain.SourceFile{ID: uuid.New(), SourceRootID: root.ID, RelativePath: candidate.RelativePath}}
			}
			status, safeError, mediaVariant := SourceProbeStatusNotAnalyzed, (*string)(nil), (*domain.MediaVariantID)(nil)
			if unchanged {
				status, safeError, mediaVariant = current.ProbeStatus, current.SafeError, current.MediaVariantID
			}
			var locationID uuid.UUID
			var change sourceLocationChange
			if err := artistSearchWriteReturning(tx, artistSearchLocationMutation,
				`INSERT INTO source_location (id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,safe_error,media_variant_id)
				VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT (source_root_id,relative_path) DO UPDATE SET
				size_bytes=EXCLUDED.size_bytes,mtime=EXCLUDED.mtime,last_seen_scan_generation=EXCLUDED.last_seen_scan_generation,
				probe_status=EXCLUDED.probe_status,safe_error=EXCLUDED.safe_error,media_variant_id=EXCLUDED.media_variant_id,updated_at=now()`,
				`new.id, `+sourceLocationChangeColumns, `id, old_variant, new_variant, changed`,
				current.ID, root.ID, candidate.RelativePath, candidate.SizeBytes, fileversion.NormalizeMTime(candidate.Mtime), generation, status, safeError, mediaVariant).
				Scan(ctx, &locationID, &change.OldVariant, &change.NewVariant, &change.Changed); err != nil {
				return fmt.Errorf("apply source enumeration: upsert location %q: %w", candidate.RelativePath, err)
			}
			if err := notifySourceLocationChanges(ctx, tx, []sourceLocationChange{change}); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`DELETE FROM source_cleanup_completion WHERE source_root_id=? AND (relative_path=? OR source_location_id=?)`, root.ID, candidate.RelativePath, locationID).Exec(ctx); err != nil {
				return fmt.Errorf("apply source enumeration: invalidate cleanup completion for %q: %w", candidate.RelativePath, err)
			}
			var existing SourceAnalysisWork
			workErr := tx.NewRaw(`SELECT * FROM source_analysis_work WHERE current_location_id=?`, locationID).Scan(ctx, &existing)
			if workErr == nil && existing.SourceRootID == root.ID && existing.ConfiguredPath == root.ConfiguredPath &&
				existing.InventoryPath == root.ConfiguredPath && existing.RelativePath == candidate.RelativePath &&
				fileversion.Same(existing.SizeBytes, existing.Mtime, candidate.SizeBytes, candidate.Mtime) {
				continue
			}
			if workErr != nil && workErr != sql.ErrNoRows {
				return fmt.Errorf("apply source enumeration: read current work: %w", workErr)
			}
			inventoryChanged = true
			affect(candidate.RelativePath)
			if unchanged {
				// Analysis was detached even though the file stat survived.
				locations = append(locations, locationID)
			}
			work := SourceAnalysisWork{ID: uuid.New(), LocationID: locationID, SourceRootID: root.ID,
				ConfiguredPath: root.ConfiguredPath, InventoryPath: root.ConfiguredPath, RelativePath: candidate.RelativePath,
				SizeBytes: candidate.SizeBytes, Mtime: fileversion.NormalizeMTime(candidate.Mtime),
				OriginScanOperationID: operation.ID}
			if err := insertAttachedSourceAnalysisWork(ctx, tx, &work); err != nil {
				return fmt.Errorf("apply source enumeration: create work for %q: %w", candidate.RelativePath, err)
			}
			steps := []SourceAnalysisStep{
				{WorkID: work.ID, Step: string(SourceStepSHA256), State: "pending"},
				{WorkID: work.ID, Step: string(SourceStepProbe), State: "pending"},
				{WorkID: work.ID, Step: string(SourceStepFingerprint), State: "pending"},
				{WorkID: work.ID, Step: string(SourceStepMetadata), State: "pending"},
			}
			if _, err := tx.NewInsert().Model(&steps).Exec(ctx); err != nil {
				return fmt.Errorf("apply source enumeration: create analysis steps for %q: %w", candidate.RelativePath, err)
			}
			if err := artistSearchWorkChanged(ctx, tx, work.ID); err != nil {
				return err
			}
		}

		if err := pruneEnumeratedLocations(ctx, tx, root.ID, missingLocations); err != nil {
			return fmt.Errorf("apply source enumeration: reconcile missing locations: %w", err)
		}
		if _, err := tx.NewDelete().Model((*SourceScanCandidate)(nil)).Where("operation_id=?", operation.ID).Exec(ctx); err != nil {
			return fmt.Errorf("apply source enumeration: remove applied candidates: %w", err)
		}
		if _, err := artistSearchUpdate(ctx, tx, artistSearchRootMutation,
			tx.NewUpdate().Model((*SourceRoot)(nil)).Set("scan_generation=?", generation).
				Set("inventory_path=?", root.ConfiguredPath).
				Set("updated_at=now()").Set("last_successful_scan_at=now()").
				Set("status=?", SourceRootStatusAvailable).Set("safe_error=NULL").
				Where("id=?", root.ID)); err != nil {
			return fmt.Errorf("apply source enumeration: update root inventory: %w", err)
		}
		if err := recordSourceScanApply(ctx, tx, root.ID, generation, operation.ID); err != nil {
			return err
		}
		if sourceRootAvailabilityChanged(root) {
			if err := notifySourceRootLibraryChanges(ctx, tx, root.ID); err != nil {
				return err
			}
		}
		folders := make([]string, 0, len(affected))
		for folder := range affected {
			folders = append(folders, folder)
		}
		sort.Strings(folders)
		var groups []uuid.UUID
		groupingPending := inventoryChanged
		if inventoryChanged {
			scope := locations
			if rootChanged {
				scope = nil
			}
			groups, err = invalidateIncomingInventory(ctx, tx, root.ID, scope)
			if err != nil {
				return fmt.Errorf("apply source enumeration: %w", err)
			}
		} else {
			// Share an outstanding refresh without advancing its revision. Take
			// the same lock as the changed-inventory path before linking the scan.
			if err := tx.NewRaw(`SELECT needs_refresh FROM incoming_grouping_state WHERE singleton FOR UPDATE`).Scan(ctx, &groupingPending); err != nil {
				return fmt.Errorf("apply source enumeration: lock grouping state: %w", err)
			}
		}
		if err := requestScanMatching(ctx, tx, operation, root.ID, generation, groups, inventoryChanged); err != nil {
			return fmt.Errorf("apply source enumeration: %w", err)
		}
		for _, workID := range invalidatedWorkIDs {
			if err := supersedeScanPipelineAnalysis(ctx, tx, workID, true); err != nil {
				return err
			}
		}
		// Take the grouping revision lock before writing pipeline folders,
		// matching the optimistic grouping publisher and analysis settlement.
		if len(folders) != 0 {
			if err := recordScanPipelineAffectedFolders(ctx, tx, operation, root.ID, folders); err != nil {
				return err
			}
		}
		if err := recordScanPipelineInventory(ctx, tx, operation, root.ID, generation, inventoryChanged, groupingPending); err != nil {
			return err
		}
		// Enumeration can detach changed files during the walk, before this
		// transaction. Include those versions as well as missing paths.
		_, err = retireDetachedSourceAnalysis(ctx, tx, root.ID, 0)
		return err
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, applyTx)
}

func pruneEnumeratedLocations(ctx context.Context, tx bun.Tx, rootID uuid.UUID, locations []SourceLocation) error {
	for _, location := range locations {
		held, err := sourceHoldExists(ctx, tx, rootID, location.ID, uuid.Nil)
		if err != nil {
			return err
		}
		if held {
			return fmt.Errorf("source location %q is pinned by a publication hold", location.RelativePath)
		}
		if err := notifyRelatedOperationChanges(ctx, tx, `target_source_location_id=?`, location.ID); err != nil {
			return err
		}
		var changes []sourceLocationChange
		deleteLocation := tx.NewDelete().Model((*SourceLocation)(nil)).Where("id=?", location.ID).
			Returning(sourceLocationChangeColumns + `, ` + artistSearchLocationDeleteMutation.keys)
		if err := artistSearchBuilder(tx, artistSearchLocationDeleteMutation, deleteLocation).
			Column("old_variant", "new_variant", "changed").Scan(ctx, &changes); err != nil {
			return err
		}
		if err := notifySourceLocationChanges(ctx, tx, changes); err != nil {
			return err
		}
	}
	return nil
}

func validSourceEnumerationScope(scope SourceEnumerationScope) bool {
	if scope.Kind == "root" {
		return scope.RelativePath == ""
	}
	return (scope.Kind == "subtree" || scope.Kind == "file") && validSourceEnumerationRelativePath(scope.RelativePath)
}

func validSourceEnumerationCandidatePath(path string) bool {
	if !validSourceEnumerationRelativePath(path) {
		return false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".flac", ".wav", ".aif", ".aiff", ".ape", ".wv", ".mp3", ".m4a", ".aac", ".ogg", ".opus", ".wma", ".mka":
		return true
	default:
		return false
	}
}

func validSourceEnumerationRelativePath(path string) bool {
	if path == "" || strings.Contains(path, "\\") || !fs.ValidPath(path) || path == "." {
		return false
	}
	return true
}
