package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type scanPipelineAnalysisWorkloadEvidence struct {
	ScanPipelineWorkload `bun:",extend"`
	UnknownScope         bool
	UnknownRetry         bool
}

// Each analysis unit is one linked work/step pair, not an operation or a root.
// Terminal receipts are historical. A failed receipt can follow its exact
// operation's retry; a different operation on the same step is not attributed.
// The job and operation IDs can survive a River redelivery, so the recorded
// work start and step claim must also belong to the current River execution.
func readScanPipelineAnalysisWorkload(
	ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int, asOf time.Time,
) (scanPipelineAnalysisWorkloadEvidence, error) {
	var workload scanPipelineAnalysisWorkloadEvidence
	err := tx.NewRaw(`WITH snapshot_clock AS (SELECT ?::timestamptz AS as_of),
	dispositions AS (
		SELECT CASE
			WHEN link.work_retired OR link.outcome IN ('succeeded','skipped','superseded') THEN NULL
			WHEN step.state IN ('succeeded','skipped') THEN NULL
			-- The step is ongoing but its execution cannot be attributed
			-- exactly. The historic failed receipt cannot settle it.
			WHEN link.outcome='failed' AND step.state IN ('queued','running') AND op.id IS NULL
				THEN 'unknown_retry'
			WHEN link.outcome='failed' AND (
				step.state IS NULL OR step.state='not_requested'
				OR (step.state='failed' AND step.last_operation_id IS DISTINCT FROM link.operation_id)
				OR (step.state='pending' AND (link.operation_id IS NULL
					OR step.last_operation_id IS DISTINCT FROM link.operation_id))
			) THEN 'unknown'
			WHEN step.state='failed' THEN 'failed'
			WHEN step.state='running' AND claim.is_current AND step.step_attempt>0
				AND step.updated_at>=delivery.attempted_at THEN 'active'
			WHEN step.state IN ('queued','running') AND op.state IN ('queued','running')
				AND delivery.state IN ('available','scheduled','retryable')
				AND delivery.scheduled_at>snapshot_clock.as_of THEN 'delayed'
			WHEN step.state='queued' AND (
				(op.state='queued' AND (
					(delivery.state IN ('available','scheduled','retryable')
							AND delivery.scheduled_at<=snapshot_clock.as_of)
					OR (delivery.state='running' AND delivery.attempt>0)))
				OR claim.is_current) THEN 'ready'
			WHEN step.state='pending' AND eligibility.current_inventory
				AND (eligibility.scan_active OR NOT eligibility.unreserved) THEN 'waiting_dependency'
			WHEN step.state='pending' AND eligibility.current_inventory THEN 'ready'
			ELSE 'blocked'
		END AS disposition
		`+scanPipelineAnalysisWorkloadJoins+`
		WHERE link.scan_operation_id=? AND link.scan_attempt=?
	)
	SELECT count(*) FILTER (WHERE disposition='active') AS active,
		count(*) FILTER (WHERE disposition='ready') AS ready,
		count(*) FILTER (WHERE disposition='waiting_dependency') AS waiting_dependency,
		count(*) FILTER (WHERE disposition='delayed') AS delayed,
		count(*) FILTER (WHERE disposition='blocked') AS blocked,
		count(*) FILTER (WHERE disposition='failed') AS failed,
		COALESCE(bool_or(disposition IN ('unknown','unknown_retry')),false) AS unknown_scope,
		COALESCE(bool_or(disposition='unknown_retry'),false) AS unknown_retry
	FROM dispositions`, asOf, scanID, attempt).Scan(ctx, &workload)
	if err != nil {
		return scanPipelineAnalysisWorkloadEvidence{}, fmt.Errorf("read scan pipeline analysis workload: %w", err)
	}
	return workload, nil
}

const scanPipelineAnalysisWorkloadJoins = `
		FROM scan_pipeline_analysis link
		CROSS JOIN snapshot_clock
		LEFT JOIN source_analysis_step step ON step.work_id=link.work_id AND step.step=link.step
			AND (link.outcome IS NULL OR link.outcome='failed')
		LEFT JOIN source_analysis_work ON source_analysis_work.id=step.work_id
		LEFT JOIN source_root root ON root.id=source_analysis_work.source_root_id
		LEFT JOIN source_location location ON location.id=source_analysis_work.current_location_id
			AND location.source_root_id=root.id
		LEFT JOIN operation op ON op.id=link.operation_id AND op.id=step.execution_operation_id
			AND op.attempt=step.execution_operation_attempt AND op.river_job_id=step.execution_job_id
			AND op.kind='analyze_source'
		LEFT JOIN river_job delivery ON ` + currentOperationDeliveryMatch + `
			AND delivery.queue='source_analysis'
		LEFT JOIN source_analysis_work_execution execution ON execution.work_id=link.work_id
			AND execution.operation_id=op.id AND execution.operation_attempt=op.attempt
			AND execution.job_id=delivery.id
		CROSS JOIN LATERAL (
			SELECT op.state='running' AND delivery.state='running' AND delivery.attempt>0
				AND op.started_at>=delivery.attempted_at
				AND execution.created_at>=delivery.attempted_at AS is_current
		) claim
		CROSS JOIN LATERAL (
			SELECT source_analysis_work.invalidated_at IS NULL
				AND location.id=source_analysis_work.location_id
				AND location.relative_path=source_analysis_work.relative_path
				AND location.size_bytes=source_analysis_work.size_bytes AND location.mtime=source_analysis_work.mtime
				AND root.inventory_path=root.configured_path
				AND source_analysis_work.inventory_path=root.inventory_path
				AND source_analysis_work.configured_path=root.configured_path AS current_inventory,
				EXISTS (SELECT 1 FROM operation scan WHERE scan.target_source_root_id=root.id
					AND scan.kind='scan_source' AND scan.state IN ('queued','running')) AS scan_active,
				(` + unreservedSourceAnalysisWork + `) AS unreserved
		) eligibility`

// The grouping coordinator records no per-run execution claim. A dirty
// partition makes an exact pending obligation eligible, not active. The run
// flag is itself the obligation when there are no remaining folder witnesses.
func readScanPipelineGroupingWorkload(
	ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int,
) (ScanPipelineWorkload, error) {
	var workload ScanPipelineWorkload
	err := tx.NewRaw(`WITH pending AS (
		SELECT GREATEST(1, count(folder.folder)) AS units
		FROM scan_pipeline_run run
		LEFT JOIN scan_pipeline_folder folder ON folder.scan_operation_id=run.scan_operation_id
			AND folder.scan_attempt=run.scan_attempt AND folder.pending
		WHERE run.scan_operation_id=? AND run.scan_attempt=? AND run.grouping_pending
		GROUP BY run.scan_operation_id,run.scan_attempt
	), grouping AS (
		SELECT EXISTS (SELECT 1 FROM incoming_grouping_state WHERE singleton AND needs_refresh) AS dirty
	)
	SELECT COALESCE(sum(units) FILTER (WHERE dirty),0) AS ready,
		COALESCE(sum(units) FILTER (WHERE NOT dirty),0) AS blocked
	FROM pending CROSS JOIN grouping`, scanID, attempt).Scan(ctx, &workload)
	if err != nil {
		return ScanPipelineWorkload{}, fmt.Errorf("read scan pipeline grouping workload: %w", err)
	}
	return workload, nil
}
