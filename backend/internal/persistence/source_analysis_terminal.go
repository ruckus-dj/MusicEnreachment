package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// RecoverTerminalSourceAnalysis handles interrupted delivery settlement without
// rerunning completed steps or releasing the holdings of a newer attempt.
func (repository *SourceInventoryRepository) RecoverTerminalSourceAnalysis(ctx context.Context, jobID int64) error {
	var candidates []struct {
		ID      uuid.UUID
		Attempt int
	}
	if err := repository.db.NewRaw(`SELECT o.id,o.attempt FROM operation o JOIN river_job j ON j.id=o.river_job_id
		WHERE j.id=? AND j.kind=? AND j.args->>'operation_id'=o.id::text
		AND j.state IN ('completed','cancelled','discarded')
		AND o.kind='analyze_source' AND o.source_analysis_mode IS NOT NULL AND o.state IN ('queued','running')`,
		jobID, SourceAnalysisJobKind).Scan(ctx, &candidates); err != nil {
		return fmt.Errorf("read terminal source analysis: %w", err)
	}
	for _, row := range candidates {
		delivery := SourceAnalysisOperationDelivery{Attempt: row.Attempt, JobID: jobID}
		complete, err := repository.SourceAnalysisDeliveryStepsComplete(ctx, row.ID, delivery)
		if errors.Is(err, ErrSourceAnalysisStale) {
			continue
		}
		if err != nil {
			return err
		}
		if complete {
			err = repository.SettleNormalizedSourceAnalysisDelivery(ctx, row.ID, delivery, "succeeded", "completed", "")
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
		if err := repository.db.NewRaw(`SELECT j.id FROM operation o JOIN river_job j ON j.id=o.river_job_id
			WHERE j.id>? AND j.kind=? AND j.args->>'operation_id'=o.id::text
			AND j.state IN ('completed','cancelled','discarded')
			AND o.kind='analyze_source' AND o.source_analysis_mode IS NOT NULL AND o.state IN ('queued','running')
			ORDER BY j.id LIMIT 128`, after, SourceAnalysisJobKind).Scan(ctx, &ids); err != nil {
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
