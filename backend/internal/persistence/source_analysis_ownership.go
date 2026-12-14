package persistence

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type sourceAnalysisWorkHold struct {
	operationID uuid.UUID
	workID      uuid.UUID
}

// Admission already owns the work or its root. Only currently attached work
// can acquire a hold; no additional work locks are needed.
func insertSourceAnalysisWorkHolds(ctx context.Context, tx bun.IDB, holds []sourceAnalysisWorkHold) error {
	if len(holds) == 0 {
		return nil
	}
	values := make([]string, 0, len(holds))
	args := make([]any, 0, 2*len(holds))
	for _, hold := range holds {
		values = append(values, "(?::uuid,?::uuid)")
		args = append(args, hold.operationID, hold.workID)
	}
	result, err := tx.NewRaw(`INSERT INTO operation_source_work_hold(operation_id,work_id)
		SELECT selected.operation_id, work.id
		FROM (VALUES `+strings.Join(values, ",")+`) selected(operation_id,work_id)
		JOIN source_analysis_work work ON work.id=selected.work_id
		WHERE work.current_location_id=work.location_id AND work.invalidated_at IS NULL`, args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("hold source analysis work: %w", err)
	}
	if err := requireRowsAffected(result, int64(len(holds)), "hold live source analysis work"); err != nil {
		return fmt.Errorf("hold source analysis work: %w: %w", ErrSourceAnalysisStale, err)
	}
	return nil
}

// validateSourceAnalysisOwnership checks work, execution and tool ownership
// after the operation's writes in the transaction. Normalized analysis
// admission validates the typed snapshot (or builds it from the exact selected
// works and steps). The tuple and work-hold foreign keys also remain in force.
func validateSourceAnalysisOwnership(ctx context.Context, tx bun.IDB, operationIDs ...uuid.UUID) error {
	if len(operationIDs) == 0 {
		return nil
	}
	var invalid []uuid.UUID
	if err := tx.NewRaw(`SELECT op.id FROM operation op
		WHERE op.id IN (?) AND (
			op.tools_read_required IS DISTINCT FROM (
				EXISTS (SELECT 1 FROM operation_tool_read_hold tool WHERE tool.operation_id=op.id))
			OR CASE
			WHEN op.source_analysis_mode IS NULL THEN
				EXISTS (SELECT 1 FROM operation_source_work_hold hold WHERE hold.operation_id=op.id)
				OR EXISTS (SELECT 1 FROM source_analysis_step step WHERE step.execution_operation_id=op.id)
				OR (op.tools_read_required AND op.state NOT IN ('queued','running') AND NOT (
					op.kind='publish_track_v1' AND op.state='failed' AND EXISTS (
						SELECT 1 FROM track_publication_attempt attempt WHERE attempt.operation_id=op.id
						AND attempt.position_id=(op.input_snapshot->>'position_id')::uuid
						AND attempt.epoch=(op.input_snapshot->>'output_epoch')::uuid)))
			WHEN op.state IN ('queued','running') THEN
				(op.input_snapshot->>'mode') IS DISTINCT FROM op.source_analysis_mode
				OR (op.input_snapshot->'rerun_target') IS DISTINCT FROM to_jsonb(op.rerun_target)
				OR (op.input_snapshot->'schema_version') IS DISTINCT FROM '1'::jsonb
				OR (op.input_snapshot->>'target_work_id')::uuid IS DISTINCT FROM op.target_work_id
				OR (op.input_snapshot->>'target_step') IS DISTINCT FROM op.target_step
				OR (SELECT count(*) FROM operation_source_work_hold hold WHERE hold.operation_id=op.id)
					IS DISTINCT FROM jsonb_array_length(op.input_snapshot->'work_ids')
				OR (op.source_analysis_mode='batch' AND jsonb_array_length(op.input_snapshot->'work_ids')<>1)
				OR (op.source_analysis_mode='single_step' AND NOT EXISTS (
					SELECT 1 FROM operation_source_work_hold hold
					WHERE hold.operation_id=op.id AND hold.work_id=op.target_work_id))
				OR EXISTS (
					SELECT 1 FROM operation_source_work_hold hold
					JOIN source_analysis_work work ON work.id=hold.work_id
					WHERE hold.operation_id=op.id AND (
						work.source_root_id IS DISTINCT FROM op.target_source_root_id
						OR (op.target_source_location_id IS NOT NULL AND work.location_id<>op.target_source_location_id)
						OR NOT EXISTS (SELECT 1 FROM jsonb_array_elements_text(op.input_snapshot->'work_ids') selected(id)
							WHERE selected.id::uuid=work.id)))
				OR EXISTS (
					SELECT 1 FROM source_analysis_step step
					WHERE step.execution_operation_id=op.id AND (
						NOT EXISTS (SELECT 1 FROM operation_source_work_hold hold
							WHERE hold.operation_id=op.id AND hold.work_id=step.work_id)
						OR CASE WHEN op.source_analysis_mode='single_step' THEN
							step.work_id<>op.target_work_id OR step.step<>op.target_step
						ELSE NOT EXISTS (SELECT 1 FROM jsonb_array_elements(op.input_snapshot->'selected_steps') selected(tuple)
							WHERE (selected.tuple->>'work_id')::uuid=step.work_id AND selected.tuple->>'step'=step.step)
						END))
			ELSE EXISTS (SELECT 1 FROM operation_source_work_hold hold WHERE hold.operation_id=op.id)
				OR EXISTS (SELECT 1 FROM operation_tool_read_hold tool WHERE tool.operation_id=op.id)
				OR EXISTS (SELECT 1 FROM source_analysis_step step WHERE step.execution_operation_id=op.id)
			END
		) LIMIT 1`, bun.List(operationIDs)).Scan(ctx, &invalid); err != nil {
		return fmt.Errorf("check source analysis ownership: %w", err)
	}
	if len(invalid) != 0 {
		return fmt.Errorf("operation %s has inconsistent holds or step execution", invalid[0])
	}
	return nil
}
