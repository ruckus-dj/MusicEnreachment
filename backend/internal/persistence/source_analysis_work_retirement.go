package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// New work always starts attached. Existing work can only lose its attachment.
func insertAttachedSourceAnalysisWork(ctx context.Context, tx bun.Tx, work *SourceAnalysisWork) error {
	if work.InvalidatedAt != nil || (work.CurrentLocationID != nil && *work.CurrentLocationID != work.LocationID) {
		return ErrSourceAnalysisStale
	}
	locationID := work.LocationID
	work.CurrentLocationID = &locationID
	if _, err := tx.NewInsert().Model(work).Exec(ctx); err != nil {
		return err
	}
	return artistSearchWorkChanged(ctx, tx, work.ID)
}

// A work ID cannot be reused. Retain the entire execution while a consumer
// can still settle it, recover a copy or use its original evidence. A failed
// publication or an unclaimed artifact is still a pin.
const disposableSourceAnalysis = `w.current_location_id IS NULL
	AND NOT EXISTS (SELECT FROM operation_source_work_hold WHERE work_id=w.id)
	AND NOT EXISTS (SELECT FROM publication_source_hold WHERE work_id=w.id)
	AND NOT EXISTS (SELECT FROM source_cleanup_owner WHERE work_id=w.id)
	AND NOT EXISTS (SELECT FROM publication_source_cleanup_hold_wait WHERE work_id=w.id)
	AND NOT EXISTS (SELECT FROM matching_local_recheck_source WHERE work_id=w.id)
	AND NOT EXISTS (SELECT FROM source_analysis_artifact WHERE work_id=w.id)
	AND NOT EXISTS (SELECT FROM scan_pipeline_analysis WHERE work_id=w.id AND outcome IS NULL)
	AND NOT EXISTS (SELECT FROM operation WHERE target_work_id=w.id AND state IN ('queued','running'))
	AND NOT EXISTS (
		SELECT FROM source_analysis_work_execution e
		LEFT JOIN operation op ON op.id=e.operation_id
		LEFT JOIN river_job job ON job.id=e.job_id
		WHERE e.work_id=w.id AND (op.state IN ('queued','running') OR job.state='running')
	)`

// Filter before LIMIT so retained versions cannot starve the next eligible
// batch. Recheck in a fresh READ COMMITTED statement under the work locks:
// an artifact or hold may have committed between the snapshot and the lock.
func retireDetachedSourceAnalysis(ctx context.Context, tx bun.Tx, rootID uuid.UUID, limit int) (int64, error) {
	var locked, ids []uuid.UUID
	scope := ""
	var args []any
	if rootID != uuid.Nil {
		scope = " AND w.source_root_id=?"
		args = append(args, rootID)
	}
	query := `SELECT w.id FROM source_analysis_work w WHERE ` + disposableSourceAnalysis + scope + ` ORDER BY w.source_root_id,w.id`
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	if err := tx.NewRaw(query+" FOR UPDATE OF w SKIP LOCKED", args...).Scan(ctx, &locked); err != nil {
		return 0, fmt.Errorf("lock detached analysis: %w", err)
	}
	if len(locked) == 0 {
		return 0, nil
	}
	if err := tx.NewRaw(`SELECT w.id FROM source_analysis_work w WHERE w.id IN (?) AND `+disposableSourceAnalysis,
		bun.List(locked)).Scan(ctx, &ids); err != nil {
		return 0, fmt.Errorf("recheck detached analysis: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	// Preserve partial results before deleting steps. Canonical results belong
	// to the digest, and scan outcomes and source cleanup receipts outlive work.
	if err := deleteSourceWorkVariantIdentities(ctx, tx, ids); err != nil {
		return 0, err
	}
	if err := retireSourceAnalysisSteps(ctx, tx, ids); err != nil {
		return 0, err
	}
	if err := notifyRelatedOperationChanges(ctx, tx, "target_work_id IN (?)", bun.List(ids)); err != nil {
		return 0, err
	}
	// Only inactive execution stamps and obsolete digest elections may
	// cascade. The artifact FK protects both work and execution.
	if _, err := artistSearchWrite(tx, artistSearchWorkMutation,
		`DELETE FROM source_analysis_work WHERE id IN (?) AND current_location_id IS NULL`, bun.List(ids)).Exec(ctx); err != nil {
		return 0, fmt.Errorf("retire detached analysis: %w", err)
	}
	return int64(len(ids)), nil
}

// Retire only the exact steps that still exist. A failed receipt remains
// historical evidence, but no longer needs a live step to measure retries.
// An unexplained absence must still report unknown in the scan dashboard.
func retireSourceAnalysisSteps(ctx context.Context, tx bun.IDB, ids []uuid.UUID) error {
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_analysis link SET work_retired=true
		FROM source_analysis_step step
		WHERE link.work_id IN (?) AND link.outcome='failed'
		  AND step.work_id=link.work_id AND step.step=link.step`, bun.List(ids)).Exec(ctx); err != nil {
		return fmt.Errorf("record retired scan analysis steps: %w", err)
	}
	if _, err := artistSearchWrite(tx, artistSearchWorkChildMutation,
		`DELETE FROM source_analysis_step WHERE work_id IN (?)`, bun.List(ids)).Exec(ctx); err != nil {
		return fmt.Errorf("retire source analysis steps: %w", err)
	}
	return nil
}

// RetireDetachedSourceAnalysis collects work whose last protection disappeared
// after enumeration, even when there is no further scan or artifact to unlink.
func (repository *SetupManagerRepository) RetireDetachedSourceAnalysis(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 500 {
		return 0, fmt.Errorf("invalid detached analysis retirement limit %d", limit)
	}
	var retired int64
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		var err error
		retired, err = retireDetachedSourceAnalysis(ctx, tx, uuid.Nil, limit)
		return err
	})
	if err != nil {
		return 0, err
	}
	return retired, nil
}
