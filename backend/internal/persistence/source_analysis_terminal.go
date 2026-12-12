package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// RecoverTerminalSourceAnalysis handles interrupted or missing deliveries
// without rerunning completed steps or releasing a newer attempt's holds.
func (repository *SourceInventoryRepository) RecoverTerminalSourceAnalysis(ctx context.Context, jobID int64) error {
	var candidates []struct {
		ID      uuid.UUID
		Attempt int
		Missing bool
	}
	if err := repository.db.NewRaw(`SELECT o.id,o.attempt,j.id IS NULL AS missing FROM operation o LEFT JOIN river_job j ON j.id=o.river_job_id
		WHERE o.river_job_id=? AND (j.id IS NULL OR (j.kind=? AND j.args->>'operation_id'=o.id::text
		AND j.state IN ('completed','cancelled','discarded')))
		AND o.kind='analyze_source' AND o.source_analysis_mode IS NOT NULL AND o.state IN ('queued','running')`,
		jobID, SourceAnalysisJobKind).Scan(ctx, &candidates); err != nil {
		return fmt.Errorf("read terminal source analysis: %w", err)
	}
	for _, row := range candidates {
		delivery := SourceAnalysisOperationDelivery{Attempt: row.Attempt, JobID: jobID}
		complete, err := repository.SourceAnalysisDeliveryStepsComplete(ctx, row.ID, delivery)
		if errors.Is(err, ErrSourceAnalysisStale) || errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if complete {
			err = repository.SettleNormalizedSourceAnalysisDelivery(ctx, row.ID, delivery, "succeeded", "completed", "")
		} else if row.Missing {
			var operation Operation
			if err := repository.db.NewSelect().Model(&operation).Where("id=?", row.ID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			err = recoverInterruptedNormalizedSourceAnalysis(ctx, repository.db, &operation, delivery,
				"The analysis delivery was lost before completion.", false, repository.riverInserter)
		} else {
			err = repository.SettleNormalizedSourceAnalysisDelivery(ctx, row.ID, delivery, "failed", "interrupted",
				"The analysis was interrupted. Retry the failed steps.")
		}
		if err != nil && !errors.Is(err, ErrSourceAnalysisStale) {
			return err
		}
	}
	return nil
}

func (repository *SourceInventoryRepository) RecoverTerminalSourceAnalysisDeliveries(ctx context.Context) error {
	var after int64
	for {
		var ids []int64
		if err := repository.db.NewRaw(`SELECT o.river_job_id FROM operation o LEFT JOIN river_job j ON j.id=o.river_job_id
			WHERE o.river_job_id>? AND (j.id IS NULL OR (j.kind=? AND j.args->>'operation_id'=o.id::text
			AND j.state IN ('completed','cancelled','discarded')))
			AND o.kind='analyze_source' AND o.source_analysis_mode IS NOT NULL AND o.state IN ('queued','running')
			ORDER BY o.river_job_id LIMIT 128`, after, SourceAnalysisJobKind).Scan(ctx, &ids); err != nil {
			return fmt.Errorf("list terminal source analysis: %w", err)
		}
		for _, id := range ids {
			if err := repository.RecoverTerminalSourceAnalysis(ctx, id); err != nil {
				return err
			}
			after = id
		}
		if len(ids) < 128 {
			return nil
		}
	}
}
