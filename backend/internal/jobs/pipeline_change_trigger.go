package jobs

import (
	"context"
	"database/sql"
	"fmt"
)

// InstallPipelineChangeTrigger installs the River-owned change notification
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
		AND tgname IN ('river_pipeline_insert', 'river_pipeline_update', 'river_pipeline_delete')`).Scan(&triggers); err != nil {
		return fmt.Errorf("check pipeline change triggers: %w", err)
	}
	if triggers == 3 {
		return nil
	}

	statements := []string{
		`CREATE OR REPLACE FUNCTION public.notify_pipeline_change() RETURNS trigger
		LANGUAGE plpgsql AS $$
		DECLARE changed boolean;
		BEGIN
			CASE TG_OP
				WHEN 'INSERT' THEN
					SELECT EXISTS (SELECT FROM new_jobs WHERE state IN ('available', 'running')) INTO changed;
				WHEN 'DELETE' THEN
					SELECT EXISTS (SELECT FROM old_jobs WHERE state IN ('available', 'running')) INTO changed;
				WHEN 'UPDATE' THEN
					SELECT EXISTS (
						SELECT FROM new_jobs n JOIN old_jobs o USING (id)
						WHERE (n.state IS DISTINCT FROM o.state OR n.queue IS DISTINCT FROM o.queue)
						  AND (n.state IN ('available', 'running') OR o.state IN ('available', 'running'))
					) INTO changed;
			END CASE;
			IF changed THEN
				PERFORM pg_notify('pipeline_changed', '');
			END IF;
			RETURN NULL;
		END;
		$$`,
		`CREATE OR REPLACE TRIGGER river_pipeline_insert AFTER INSERT ON public.river_job
		REFERENCING NEW TABLE AS new_jobs FOR EACH STATEMENT EXECUTE FUNCTION public.notify_pipeline_change()`,
		`CREATE OR REPLACE TRIGGER river_pipeline_update AFTER UPDATE ON public.river_job
		REFERENCING OLD TABLE AS old_jobs NEW TABLE AS new_jobs
		FOR EACH STATEMENT EXECUTE FUNCTION public.notify_pipeline_change()`,
		`CREATE OR REPLACE TRIGGER river_pipeline_delete AFTER DELETE ON public.river_job
		REFERENCING OLD TABLE AS old_jobs FOR EACH STATEMENT EXECUTE FUNCTION public.notify_pipeline_change()`,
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
