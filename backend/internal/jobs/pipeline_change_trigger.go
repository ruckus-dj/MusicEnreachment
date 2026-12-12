package jobs

import (
	"context"
	"database/sql"
	"fmt"
)

// InstallPipelineChangeTrigger installs the River-owned change notifications
// after River's migrations have created its tables. It is idempotent and runs
// once at application startup: application migrations may execute before River
// exists, so this DDL cannot live in the application migration history.
func InstallPipelineChangeTrigger(ctx context.Context, database *sql.DB) error {
	if database == nil {
		return fmt.Errorf("install pipeline change trigger: database is required")
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("install pipeline change trigger: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var triggers int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_trigger
		WHERE tgrelid = 'public.river_job'::regclass
		AND tgfoid = to_regprocedure('public.notify_pipeline_delivery_outcome_change()')
		AND tgname IN ('river_pipeline_insert', 'river_pipeline_update', 'river_pipeline_delete')`).Scan(&triggers); err != nil {
		return fmt.Errorf("check pipeline change triggers: %w", err)
	}
	if triggers == 3 {
		return nil
	}

	statements := []string{
		`CREATE OR REPLACE FUNCTION public.notify_pipeline_delivery_outcome_change() RETURNS trigger
		LANGUAGE plpgsql AS $$
		DECLARE
			changed boolean;
			execution_changed boolean;
		BEGIN
			CASE TG_OP
				WHEN 'INSERT' THEN
					SELECT EXISTS (SELECT FROM new_jobs WHERE state IN ('available','running','retryable','scheduled','discarded','cancelled')
						OR (state='completed' AND metadata->'output'->'delivery_failed'='true'::jsonb)) INTO changed;
					SELECT EXISTS (
						SELECT FROM new_jobs job JOIN public.operation op ON op.river_job_id=job.id
						WHERE job.state IN ('available','pending','scheduled','running','retryable') AND op.state IN ('queued','running')
						  AND job.args->>'operation_id'=op.id::text
					) INTO execution_changed;
				WHEN 'DELETE' THEN
					SELECT EXISTS (SELECT FROM old_jobs WHERE state IN ('available','running','retryable','scheduled','discarded','cancelled')
						OR (state='completed' AND metadata->'output'->'delivery_failed'='true'::jsonb)) INTO changed;
					SELECT EXISTS (
						SELECT FROM old_jobs job JOIN public.operation op ON op.river_job_id=job.id
						WHERE job.state IN ('available','pending','scheduled','running','retryable') AND op.state IN ('queued','running')
						  AND job.args->>'operation_id'=op.id::text
					) INTO execution_changed;
				WHEN 'UPDATE' THEN
					SELECT EXISTS (
						SELECT FROM new_jobs n JOIN old_jobs o USING (id)
						WHERE n.state IS DISTINCT FROM o.state OR n.queue IS DISTINCT FROM o.queue
							OR n.scheduled_at IS DISTINCT FROM o.scheduled_at
							OR n.metadata->'output' IS DISTINCT FROM o.metadata->'output'
					) INTO changed;
					SELECT EXISTS (
						SELECT FROM new_jobs n JOIN old_jobs o USING (id)
						LEFT JOIN public.matching_delivery registered ON n.kind IN ('matching_evaluation_v1','matching_artist_calculation_v1','matching_fallback_calculation_v1')
							AND registered.river_job_id=n.id AND registered.consumed_at IS NULL
						LEFT JOIN public.matching_run run ON run.id=registered.run_id AND run.quiesced_at IS NULL
						JOIN public.operation op ON (op.river_job_id=n.id OR (op.id=run.operation_id AND op.attempt=registered.operation_attempt))
						WHERE (n.args->>'operation_id'=op.id::text OR o.args->>'operation_id'=op.id::text) AND (
							(op.state IN ('queued','running') AND (
								CASE WHEN n.state IN ('available','pending','scheduled') THEN 'queued'
									WHEN n.state IN ('running','retryable') THEN n.state::text END IS DISTINCT FROM
								CASE WHEN o.state IN ('available','pending','scheduled') THEN 'queued'
									WHEN o.state IN ('running','retryable') THEN o.state::text END
								OR (n.state='retryable' AND n.scheduled_at IS DISTINCT FROM o.scheduled_at)
								OR (n.state='running' AND n.attempt IS DISTINCT FROM o.attempt)
								OR n.args->>'operation_id' IS DISTINCT FROM o.args->>'operation_id'
								OR n.kind IS DISTINCT FROM o.kind OR n.queue IS DISTINCT FROM o.queue
							)) OR (op.state='failed' AND op.river_job_id=n.id AND n.state='completed'
								AND n.metadata->'output'->'delivery_failed'='true'::jsonb
								AND n.metadata->'output' IS DISTINCT FROM o.metadata->'output')
						)
					) INTO execution_changed;
			END CASE;
			IF changed THEN
				PERFORM pg_notify('pipeline_changed', '');
			END IF;
			-- No operation row changed. Wake only shared operation subscribers.
			IF execution_changed THEN
				PERFORM pg_notify('operation_changed', '');
			END IF;
			RETURN NULL;
		END;
		$$`,
		`CREATE OR REPLACE TRIGGER river_pipeline_insert AFTER INSERT ON public.river_job
		REFERENCING NEW TABLE AS new_jobs FOR EACH STATEMENT EXECUTE FUNCTION public.notify_pipeline_delivery_outcome_change()`,
		`CREATE OR REPLACE TRIGGER river_pipeline_update AFTER UPDATE ON public.river_job
		REFERENCING OLD TABLE AS old_jobs NEW TABLE AS new_jobs
		FOR EACH STATEMENT EXECUTE FUNCTION public.notify_pipeline_delivery_outcome_change()`,
		`CREATE OR REPLACE TRIGGER river_pipeline_delete AFTER DELETE ON public.river_job
		REFERENCING OLD TABLE AS old_jobs FOR EACH STATEMENT EXECUTE FUNCTION public.notify_pipeline_delivery_outcome_change()`,
		`DROP FUNCTION IF EXISTS public.notify_pipeline_delivery_and_execution_change()`,
		`DROP FUNCTION IF EXISTS public.notify_pipeline_and_execution_change()`,
		`DROP FUNCTION IF EXISTS public.notify_pipeline_and_retry_change()`,
		`DROP FUNCTION IF EXISTS public.notify_pipeline_change()`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("install pipeline change trigger: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("install pipeline change trigger: %w", err)
	}
	return nil
}
