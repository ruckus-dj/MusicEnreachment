package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// SourceAnalysisExecution is one exact work/step execution triple owned by a
// normalized operation delivery.
type SourceAnalysisExecution struct {
	Work           SourceAnalysisWork
	Step           SourceAnalysisStep
	ExistingSHA256 *[sha256.Size]byte
}

// ListNormalizedSourceAnalysisExecution reads the queued work/step/digest
// projection from one repeatable-read snapshot. The delivery fence is still
// validated by ClaimSourceAnalysisStep and every apply transition; this read
// only decides which independent work groups the delivery may attempt.
func (repository *SourceInventoryRepository) ListNormalizedSourceAnalysisExecution(ctx context.Context, operationID uuid.UUID, operationAttempt int, jobID int64) ([]SourceAnalysisExecution, error) {
	var result []SourceAnalysisExecution
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		rows := make([]struct {
			WorkID uuid.UUID `bun:"work_id,type:uuid"`
			Step   string    `bun:"step"`
		}, 0)
		if err := tx.NewSelect().TableExpr("source_analysis_step AS s").ColumnExpr("s.work_id, s.step").
			Where("s.execution_operation_id = ? AND s.execution_operation_attempt = ? AND s.execution_job_id = ? AND s.state = 'queued'", operationID, operationAttempt, jobID).
			Where("EXISTS (SELECT 1 FROM source_analysis_work w WHERE w.id=s.work_id AND w.current_location_id IS NOT NULL AND w.current_location_id=w.location_id)").
			OrderExpr("s.work_id, s.step").Scan(ctx, &rows); err != nil {
			return fmt.Errorf("list normalized source analysis execution: %w", err)
		}
		for _, row := range rows {
			work, _, err := readNormalizedSourceAnalysisWork(ctx, tx, row.WorkID)
			if err != nil {
				return err
			}
			if work.InvalidatedAt != nil || work.CurrentLocationID == nil || *work.CurrentLocationID != work.LocationID {
				return fmt.Errorf("list normalized source analysis execution: work is no longer current: %w", ErrSourceAnalysisStale)
			}
			step := new(SourceAnalysisStep)
			if err := tx.NewSelect().Model(step).Where("work_id = ? AND step = ?", row.WorkID, row.Step).Scan(ctx); err != nil {
				return fmt.Errorf("read normalized source analysis step: %w", err)
			}
			execution := SourceAnalysisExecution{Work: *work, Step: *step}
			var digest []byte
			if err := tx.NewRaw(`SELECT v.source_sha256 FROM source_analysis_step s JOIN media_variant v ON v.id=s.success_sha_variant_id WHERE s.work_id=? AND s.step='sha256' AND s.state='succeeded' AND s.success_sha_variant_id IS NOT NULL`, work.ID).Scan(ctx, &digest); err != nil && err != sql.ErrNoRows {
				return fmt.Errorf("read existing source digest: %w", err)
			}
			if len(digest) == sha256.Size {
				var value [sha256.Size]byte
				copy(value[:], digest)
				execution.ExistingSHA256 = &value
			}
			result = append(result, execution)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (repository *SourceInventoryRepository) GetNormalizedSourceAnalysisWork(ctx context.Context, workID uuid.UUID) (*SourceAnalysisWork, *SourceLocation, error) {
	return readNormalizedSourceAnalysisWork(ctx, repository.db, workID)
}

func readNormalizedSourceAnalysisWork(ctx context.Context, database bun.IDB, workID uuid.UUID) (*SourceAnalysisWork, *SourceLocation, error) {
	work := new(SourceAnalysisWork)
	if err := database.NewSelect().Model(work).Where("id = ?", workID).
		Where("(current_location_id IS NOT NULL AND current_location_id=location_id) OR invalidated_at IS NOT NULL").Scan(ctx); err != nil {
		return nil, nil, fmt.Errorf("read normalized source analysis work: %w", err)
	}
	location := new(SourceLocation)
	if err := database.NewSelect().Model(location).Where("id = ? AND source_root_id = ?", work.LocationID, work.SourceRootID).Scan(ctx); err != nil {
		if err == sql.ErrNoRows && work.InvalidatedAt != nil {
			return work, nil, nil
		}
		return nil, nil, fmt.Errorf("read normalized source analysis location: %w", err)
	}
	return work, location, nil
}

// GetSourceAnalysisInputSnapshot reads the immutable work identity, its
// location, and the source root from one repeatable-read snapshot. It performs
// no file IO and takes no row locks. Callers still enforce the delivery and
// current-work fences before publishing anything.
func (repository *SourceInventoryRepository) GetSourceAnalysisInputSnapshot(ctx context.Context, workID uuid.UUID) (*SourceAnalysisWork, *SourceLocation, *SourceRoot, error) {
	if workID == uuid.Nil {
		return nil, nil, nil, fmt.Errorf("read source analysis input snapshot: valid work identity is required")
	}
	var work *SourceAnalysisWork
	var location *SourceLocation
	var root *SourceRoot
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		work, location, err = readNormalizedSourceAnalysisWork(ctx, tx, workID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("read source analysis input snapshot: %w", ErrSourceAnalysisStale)
			}
			return err
		}
		root = new(SourceRoot)
		if err := tx.NewSelect().Model(root).ColumnExpr("source_root.*").Where("id = ?", work.SourceRootID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("read source analysis input snapshot: source root is missing: %w", ErrSourceAnalysisStale)
			}
			return fmt.Errorf("read source analysis input snapshot root: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return work, location, root, nil
}

func (repository *SourceInventoryRepository) CheckNormalizedSourceAnalysisToolHold(ctx context.Context, operationID, installationID uuid.UUID, operationAttempt int, jobID int64, step string) error {
	var held bool
	err := repository.db.NewRaw(`SELECT EXISTS(
		SELECT 1 FROM operation o JOIN operation_tool_read_hold h ON h.operation_id=o.id
		JOIN source_analysis_step s ON s.execution_operation_id=o.id
		WHERE o.id=? AND o.state='running' AND o.attempt=? AND o.river_job_id=?
		AND h.installation_id=? AND s.execution_operation_attempt=? AND s.execution_job_id=? AND s.step=? AND s.state='running'
	)`, operationID, operationAttempt, jobID, installationID, operationAttempt, jobID, step).Scan(ctx, &held)
	if err != nil {
		return fmt.Errorf("check source analysis tool hold: %w", err)
	}
	if !held {
		return fmt.Errorf("source analysis tool hold is no longer current")
	}
	return nil
}
