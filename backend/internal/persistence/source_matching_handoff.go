package persistence

import (
	"context"
	"fmt"

	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// A completed traversal is not a matching predecessor unless it committed
// grouping work, shares an outstanding generation, or produced usable analysis.
func insertSourceScanMatchingHandoff(ctx context.Context, tx bun.Tx, scan *Operation, client RiverInserter) error {
	var hasAnalysis, hasPipelineWork bool
	if err := tx.NewRaw(`SELECT
		EXISTS (SELECT 1 FROM source_analysis_work work
			JOIN source_analysis_step step ON step.work_id=work.id AND step.state='succeeded'
			WHERE work.origin_scan_operation_id=?),
		EXISTS (SELECT 1 FROM scan_pipeline_run run
			WHERE run.scan_operation_id=? AND run.scan_attempt=? AND (
				run.grouping_pending OR EXISTS (SELECT 1 FROM scan_pipeline_match_request request
					WHERE request.scan_operation_id=run.scan_operation_id AND request.scan_attempt=run.scan_attempt)
			))`, scan.ID, scan.ID, scan.Attempt).Scan(ctx, &hasAnalysis, &hasPipelineWork); err != nil {
		return fmt.Errorf("read scan matching handoff obligations: %w", err)
	}
	if !hasAnalysis && (!hasPipelineWork || client == nil) {
		return nil
	}
	return insertSourceMatchingHandoff(ctx, tx, scan, "scan_success", client)
}

// insertSourceMatchingHandoff registers the source event and its exact River
// delivery in the producer's transaction. Unwired isolated callers retain the
// existing outbox behavior; production must install the inserter.
func insertSourceMatchingHandoff(ctx context.Context, tx bun.Tx, operation *Operation, reason string, client RiverInserter) error {
	if err := insertIncomingMatchingReconcileEvent(ctx, tx, operation, reason); err != nil {
		return err
	}
	if client == nil {
		return nil
	}
	var event IncomingMatchingReconcileEvent
	if err := tx.NewRaw(`SELECT * FROM incoming_matching_reconcile_event
		WHERE source_operation_id=? AND source_attempt=? AND reason=? FOR UPDATE`,
		operation.ID, operation.Attempt, reason).Scan(ctx, &event); err != nil {
		return fmt.Errorf("source matching handoff: read event: %w", err)
	}
	if event.State != "pending" {
		return nil
	}
	result, err := client.InsertTx(ctx, tx.Tx, IncomingMatchingReconcileJobArgs{EventID: event.ID}, &river.InsertOpts{MaxAttempts: 20})
	if err != nil {
		return fmt.Errorf("source matching handoff: insert River job: %w", err)
	}
	if result == nil || result.Job == nil || result.Job.ID < 1 {
		return fmt.Errorf("source matching handoff: River returned no job identity")
	}
	if _, err := tx.NewRaw(`UPDATE incoming_matching_reconcile_event
		SET state='dispatched',registered_job_id=?,dispatched_at=now(),highest_delivery_attempt=0,delivery_claimed=false
		WHERE id=? AND state='pending'`, result.Job.ID, event.ID).Exec(ctx); err != nil {
		return fmt.Errorf("source matching handoff: register River job: %w", err)
	}
	return nil
}
