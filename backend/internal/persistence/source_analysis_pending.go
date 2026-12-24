package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

// SourceAnalysisPendingWork is current immutable work with only its pending steps.
type SourceAnalysisPendingWork struct {
	Work     SourceAnalysisWork
	Root     SourceRoot
	Location SourceLocation
	Steps    []SourceAnalysisStep
}

const unreservedSourceAnalysisWork = `
	NOT EXISTS (SELECT 1 FROM operation_source_work_hold hold WHERE hold.work_id=source_analysis_work.id)
	AND NOT EXISTS (SELECT 1 FROM source_cleanup_owner owner
		WHERE owner.work_id=source_analysis_work.id OR owner.source_location_id=source_analysis_work.location_id)`

const pendingOrSuccessfulSHA = `EXISTS (SELECT 1 FROM source_analysis_step sha
	WHERE sha.work_id=source_analysis_work.id AND sha.step='sha256'
	AND (sha.state='pending' OR (sha.state='succeeded' AND sha.success_sha_variant_id IS NOT NULL)))`

// ListPendingSourceAnalysisRoots returns current roots with unreserved pending
// work. An active scan blocks admission, but analysis only holds its own work
// version. Failed work is deliberately excluded.
func (repository *SourceInventoryRepository) ListPendingSourceAnalysisRoots(ctx context.Context) ([]SourceRoot, error) {
	var roots []SourceRoot
	err := repository.db.NewSelect().Model(&roots).
		Where("source_root.inventory_path = source_root.configured_path").
		Where("NOT EXISTS (SELECT 1 FROM operation o WHERE o.target_source_root_id=source_root.id AND o.kind='scan_source' AND o.state IN ('queued','running'))").
		Where(`EXISTS (SELECT 1 FROM source_analysis_work
			JOIN source_analysis_step s ON s.work_id=source_analysis_work.id
			WHERE source_analysis_work.source_root_id=source_root.id
			AND source_analysis_work.configured_path=source_root.configured_path
			AND source_analysis_work.inventory_path=source_root.inventory_path
			AND source_analysis_work.current_location_id=source_analysis_work.location_id
			AND source_analysis_work.invalidated_at IS NULL AND s.state='pending'
			AND ` + pendingOrSuccessfulSHA + ` AND ` + unreservedSourceAnalysisWork + `)`).
		Order("source_root.id").Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pending source analysis roots: %w", err)
	}
	return roots, nil
}

// ListPendingSourceAnalysisWork reads current, immutable work and only its
// pending step rows. Admission revalidates all of these facts under locks.
func (repository *SourceInventoryRepository) ListPendingSourceAnalysisWork(ctx context.Context, rootID uuid.UUID) ([]SourceAnalysisPendingWork, error) {
	return repository.readPendingSourceAnalysisWork(ctx, rootID, nil)
}

// ReadPendingSourceAnalysisWorkBatch rereads only the requested work identities.
func (repository *SourceInventoryRepository) ReadPendingSourceAnalysisWorkBatch(ctx context.Context, rootID uuid.UUID, workIDs []uuid.UUID) ([]SourceAnalysisPendingWork, error) {
	if len(workIDs) == 0 {
		return nil, nil
	}
	return repository.readPendingSourceAnalysisWork(ctx, rootID, workIDs)
}

func (repository *SourceInventoryRepository) readPendingSourceAnalysisWork(ctx context.Context, rootID uuid.UUID, workIDs []uuid.UUID) ([]SourceAnalysisPendingWork, error) {
	var rows []SourceAnalysisPendingWork
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		root := new(SourceRoot)
		if err := tx.NewSelect().Model(root).Where("id=?", rootID).Scan(ctx); err != nil {
			return fmt.Errorf("read pending source analysis root: %w", err)
		}
		if root.Stale() || root.InventoryPath == nil || *root.InventoryPath != root.ConfiguredPath {
			return nil
		}
		newQuery := func(works *[]SourceAnalysisWork) *bun.SelectQuery {
			return tx.NewSelect().Model(works).Where("source_root_id=?", rootID).
				Where("configured_path=? AND inventory_path=?", root.ConfiguredPath, *root.InventoryPath).
				Where("invalidated_at IS NULL AND current_location_id=location_id").
				Where("EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.work_id=source_analysis_work.id AND s.state='pending')").
				Where(pendingOrSuccessfulSHA).Where(unreservedSourceAnalysisWork).
				Order("id")
		}
		works := make([]SourceAnalysisWork, 0)
		if workIDs == nil {
			if err := newQuery(&works).Scan(ctx); err != nil {
				return fmt.Errorf("list pending source analysis work: %w", err)
			}
		} else {
			for _, chunk := range uuidChunks(workIDs) {
				batch := make([]SourceAnalysisWork, 0, len(chunk))
				if err := newQuery(&batch).Where("id IN (?)", bun.List(chunk)).Scan(ctx); err != nil {
					return fmt.Errorf("list pending source analysis work: %w", err)
				}
				works = append(works, batch...)
			}
		}
		if len(works) == 0 {
			return nil
		}
		locationIDs := make([]uuid.UUID, 0, len(works))
		pendingWorkIDs := make([]uuid.UUID, 0, len(works))
		for _, work := range works {
			locationIDs = append(locationIDs, work.LocationID)
			pendingWorkIDs = append(pendingWorkIDs, work.ID)
		}
		locations := make([]SourceLocation, 0, len(works))
		for _, chunk := range uuidChunks(locationIDs) {
			var batch []SourceLocation
			if err := tx.NewSelect().Model(&batch).Where("source_root_id=?", rootID).Where("id IN (?)", bun.List(chunk)).Scan(ctx); err != nil {
				return fmt.Errorf("read pending source analysis locations: %w", err)
			}
			locations = append(locations, batch...)
		}
		locationByID := make(map[uuid.UUID]SourceLocation, len(locations))
		for _, location := range locations {
			locationByID[location.ID] = location
		}
		steps := make([]SourceAnalysisStep, 0, len(works)*3)
		for _, chunk := range uuidChunks(pendingWorkIDs) {
			var batch []SourceAnalysisStep
			if err := tx.NewSelect().Model(&batch).Where("work_id IN (?)", bun.List(chunk)).Where("state='pending'").Order("work_id", "step").Scan(ctx); err != nil {
				return fmt.Errorf("list pending source analysis steps: %w", err)
			}
			steps = append(steps, batch...)
		}
		stepsByWork := make(map[uuid.UUID][]SourceAnalysisStep, len(works))
		for _, step := range steps {
			stepsByWork[step.WorkID] = append(stepsByWork[step.WorkID], step)
		}
		for _, work := range works {
			location, exists := locationByID[work.LocationID]
			if !exists {
				continue
			}
			if location.RelativePath != work.RelativePath ||
				!fileversion.Same(location.SizeBytes, location.Mtime, work.SizeBytes, work.Mtime) {
				continue
			}
			workSteps := stepsByWork[work.ID]
			// Retained steps are readmitted individually. Only the SHA intent
			// can run until its delivery commits a successful digest.
			for _, step := range workSteps {
				if step.Step == string(SourceStepSHA256) && len(step.InputSnapshot) != 0 && string(step.InputSnapshot) != "null" {
					workSteps = []SourceAnalysisStep{step}
					break
				}
			}
			if len(workSteps) != 0 {
				rows = append(rows, SourceAnalysisPendingWork{Work: work, Root: *root, Location: location, Steps: workSteps})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Work.ID.String() < rows[j].Work.ID.String() })
	return rows, nil
}

func uuidChunks(ids []uuid.UUID) [][]uuid.UUID {
	const chunkSize = 500
	chunks := make([][]uuid.UUID, 0, (len(ids)+chunkSize-1)/chunkSize)
	for len(ids) > 0 {
		size := min(len(ids), chunkSize)
		chunks = append(chunks, ids[:size])
		ids = ids[size:]
	}
	return chunks
}

// FailPendingSourceAnalysisStep records a safe prerequisite failure without
// manufacturing an operation. It cannot overwrite a step another admission
// already queued or claimed.
func (repository *SourceInventoryRepository) FailPendingSourceAnalysisStep(ctx context.Context, rootID, workID uuid.UUID, step SourceStepName, safeError string) (bool, error) {
	if rootID == uuid.Nil || workID == uuid.Nil || !validSourceStep(step) || safeError == "" {
		return false, fmt.Errorf("fail pending source analysis step: valid identity and safe error are required")
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := lockToolsMoveReaders(ctx, tx); err != nil {
			return fmt.Errorf("fail pending source analysis step: lock tools-root readers: %w", err)
		}
		moving, err := activeToolsMoveExists(ctx, tx)
		if err != nil {
			return fmt.Errorf("fail pending source analysis step: check tools-root move: %w", err)
		}
		if moving {
			return fmt.Errorf("fail pending source analysis step: %w", ErrToolsRootMoveActive)
		}
		root := new(SourceRoot)
		if err := tx.NewRaw(`SELECT * FROM source_root WHERE id=? FOR SHARE`, rootID).Scan(ctx, root); err != nil {
			return fmt.Errorf("fail pending source analysis step: lock root: %w", err)
		}
		_, active, err := activeSourceRootMutationExists(ctx, tx, rootID)
		if err != nil {
			return fmt.Errorf("fail pending source analysis step: check active scan: %w", err)
		}
		if active {
			return nil
		}
		var locationID uuid.UUID
		if err := tx.NewRaw(`SELECT location_id FROM source_analysis_work WHERE id=? AND source_root_id=?`, workID, rootID).Scan(ctx, &locationID); err != nil {
			return fmt.Errorf("fail pending source analysis step: read work: %w", err)
		}
		location := new(SourceLocation)
		if err := tx.NewRaw(`SELECT * FROM source_location WHERE id=? AND source_root_id=? FOR UPDATE`, locationID, rootID).Scan(ctx, location); err != nil {
			return fmt.Errorf("fail pending source analysis step: lock location: %w", err)
		}
		work := new(SourceAnalysisWork)
		if err := tx.NewRaw(`SELECT * FROM source_analysis_work WHERE id=? AND source_root_id=? FOR UPDATE`, workID, rootID).Scan(ctx, work); err != nil {
			return fmt.Errorf("fail pending source analysis step: lock work: %w", err)
		}
		if root.Stale() || root.InventoryPath == nil || *root.InventoryPath != work.InventoryPath ||
			root.ConfiguredPath != work.ConfiguredPath || work.InvalidatedAt != nil || work.CurrentLocationID == nil ||
			*work.CurrentLocationID != work.LocationID || *work.CurrentLocationID != location.ID ||
			location.RelativePath != work.RelativePath ||
			!fileversion.Same(location.SizeBytes, location.Mtime, work.SizeBytes, work.Mtime) {
			return nil
		}
		reserved, err := sourceAnalysisWorkReserved(ctx, tx, work.ID, location.ID)
		if err != nil {
			return fmt.Errorf("fail pending source analysis step: check work reservation: %w", err)
		}
		if reserved {
			return nil
		}
		result, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `UPDATE source_analysis_step SET state='failed',safe_error=?,skip_reason=NULL,updated_at=now()
			WHERE work_id=? AND step=? AND state='pending'`, safeError, workID, step).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail pending source analysis step: update step: %w", err)
		}
		count, err := result.RowsAffected()
		changed = count != 0
		if err != nil || !changed {
			return err
		}
		if step == SourceStepSHA256 {
			if err := failPendingAfterSHA(ctx, tx, tx.NewSelect().ColumnExpr("?::uuid", workID)); err != nil {
				return err
			}
		}
		return recordScanPipelineAnalysis(ctx, tx, workID, step, false)
	})
	return changed, err
}

// A recovered SHA can run alone while siblings still carry their original
// pending intents. Close their scan receipts without assigning them to a
// delivery that never selected them. A later retry is a separate attempt.
func failPendingAfterSHA(ctx context.Context, tx bun.IDB, workIDs *bun.SelectQuery) error {
	query := artistSearchMutationCTEs(artistSearchWorkChildMutation, `
		UPDATE source_analysis_step AS pending
		SET state='failed',safe_error=sha.safe_error,updated_at=now()
		FROM source_analysis_step sha
		WHERE sha.work_id IN (?) AND sha.step='sha256' AND sha.state='failed'
		  AND pending.work_id=sha.work_id AND pending.state='pending'`,
		"pending.step, pending.safe_error")
	if _, err := tx.NewRaw(query+`
		UPDATE scan_pipeline_analysis link
		SET outcome='failed',safe_error=failed.safe_error,settled_at=clock_timestamp()
		FROM artist_search_change failed
		WHERE link.work_id=failed.new_key AND link.step=failed.step AND link.outcome IS NULL`, workIDs).Exec(ctx); err != nil {
		return fmt.Errorf("fail pending analysis after SHA-256 failure: %w", err)
	}
	return nil
}

func failPendingAfterOperationSHA(ctx context.Context, tx bun.IDB, operationID uuid.UUID) error {
	return failPendingAfterSHA(ctx, tx, tx.NewSelect().Table("operation_source_work_hold").Column("work_id").Where("operation_id=?", operationID))
}

// sourceAnalysisWorkReserved checks ownership under the caller's root and
// location locks. Analysis reserves a work version; cleanup owns the location.
func sourceAnalysisWorkReserved(ctx context.Context, tx bun.Tx, workID, locationID uuid.UUID) (bool, error) {
	var reserved bool
	err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM operation_source_work_hold WHERE work_id=?)
		OR EXISTS(SELECT 1 FROM source_cleanup_owner WHERE work_id=? OR source_location_id=?)`, workID, workID, locationID).
		Scan(ctx, &reserved)
	return reserved, err
}
