package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

const riverTerminalChannel = "river_terminal"

// InstallRiverTerminalTrigger installs a committed wake for owned terminal jobs
// after River's migrations. It is safe to call again at startup.
func InstallRiverTerminalTrigger(ctx context.Context, database *sql.DB) error {
	if database == nil {
		return fmt.Errorf("install River terminal trigger: database is required")
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("install River terminal trigger: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []string{
		`CREATE OR REPLACE FUNCTION public.notify_river_terminal() RETURNS trigger
		LANGUAGE plpgsql AS $$
		DECLARE job_id bigint;
		BEGIN
			FOR job_id IN
				SELECT n.id FROM new_jobs n JOIN old_jobs o USING (id)
				WHERE (n.kind IN ('scan_source_v1', 'analyze_source_v1', 'publication_auto_album_v1',
					'automatic_album_first_lyrics_v1', 'automatic_album_first_cover_v1', 'automatic_album_position_v1',
					'publish_track_v1', 'prepare_publication_assets_v1', 'prepare_publication_lyrics_v1',
					'library_edition_artwork_v1', 'library_artist_photo_v1', 'publication_source_cleanup_request_v1',
					'cleanup_publication_sources_v1', 'retry_publication_sources_v1',
					'cleanup_source_analysis_artifacts_v1',
					'incoming_matching_reconcile_v1', 'matching_evaluation_v1', 'matching_artist_calculation_v1', 'matching_fallback_calculation_v1', 'matching_apply_v1',
					'matching_local_recheck_due_v1', 'matching_local_recheck_fetch_v1', 'matching_local_recheck_settlement_v1',
					'musicbrainz_catalog_entity_v1', 'musicbrainz_artist_card_v1', 'musicbrainz_ttl_fetch_v1',
					'provider_fetch_v1', 'genre_catalog_refresh_v1', 'operation_v1')
					OR (n.kind='source_analysis_root_wake_v1' AND n.state IN ('cancelled','discarded'))
					OR 'melotrove-tool-installation' = ANY(n.tags))
				  AND n.state IN ('completed', 'cancelled', 'discarded')
				  AND o.state NOT IN ('completed', 'cancelled', 'discarded')
			LOOP
				PERFORM pg_notify('river_terminal', job_id::text);
			END LOOP;
			RETURN NULL;
		END;
		$$`,
		`CREATE OR REPLACE TRIGGER river_terminal_update AFTER UPDATE ON public.river_job
		REFERENCING OLD TABLE AS old_jobs NEW TABLE AS new_jobs
		FOR EACH STATEMENT EXECUTE FUNCTION public.notify_river_terminal()`,
		`CREATE OR REPLACE FUNCTION public.notify_river_asset_delivery_deleted() RETURNS trigger
		LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_notify('river_terminal', id::text) FROM deleted_jobs
			WHERE state NOT IN ('completed','cancelled','discarded')
			AND kind IN ('scan_source_v1','analyze_source_v1','source_analysis_root_wake_v1','publish_track_v1','prepare_publication_assets_v1','prepare_publication_lyrics_v1',
				'incoming_matching_reconcile_v1','matching_evaluation_v1','matching_artist_calculation_v1',
				'matching_fallback_calculation_v1','matching_apply_v1',
				'matching_local_recheck_due_v1','matching_local_recheck_fetch_v1','matching_local_recheck_settlement_v1',
				'matching_recheck_moved_finalize_v1',
				'automatic_album_first_lyrics_v1','automatic_album_first_cover_v1','musicbrainz_catalog_entity_v1',
				'publication_auto_album_v1','automatic_album_position_v1',
				'musicbrainz_artist_card_v1','musicbrainz_ttl_fetch_v1','provider_fetch_v1','genre_catalog_refresh_v1',
				'library_artist_photo_v1','library_edition_artwork_v1','operation_v1',
				'cleanup_source_analysis_artifacts_v1','cleanup_publication_sources_v1','retry_publication_sources_v1',
				'obsolete_publication_output_cleanup_v1','delete_library_v1','publication_source_cleanup_request_v1');
			RETURN NULL;
		END;
		$$`,
		`CREATE OR REPLACE TRIGGER river_asset_delivery_deleted AFTER DELETE ON public.river_job
		REFERENCING OLD TABLE AS deleted_jobs
		FOR EACH STATEMENT EXECUTE FUNCTION public.notify_river_asset_delivery_deleted()`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("install River terminal trigger: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("install River terminal trigger: %w", err)
	}
	return nil
}

// RunRiverTerminalListener subscribes before catchUp on every connection.
// Both callbacks must be safe to repeat: catchUp closes notification gaps and
// recovers any job whose individual handling failed.
func RunRiverTerminalListener(
	ctx context.Context,
	config *pgx.ConnConfig,
	recoverOne func(context.Context, int64) error,
	catchUp func(context.Context) error,
	logger *slog.Logger,
) {
	runCommittedNotifications(ctx, config, riverTerminalChannel, func(ctx context.Context, payload string) error {
		id, err := strconv.ParseInt(payload, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != payload {
			return fmt.Errorf("invalid River terminal job ID")
		}
		started := time.Now()
		if err := recoverOne(ctx, id); err != nil {
			slog.WarnContext(ctx, "terminal delivery recovery", "job_id", id, "stage", "dispatching",
				"reason", maintenanceReason(err), "duration_ms", time.Since(started).Milliseconds())
			return fmt.Errorf("recover River terminal job %d: %w", id, err)
		}
		slog.DebugContext(ctx, "terminal delivery recovery", "job_id", id, "stage", "dispatching",
			"reason", "ok", "duration_ms", time.Since(started).Milliseconds())
		return nil
	}, catchUp, logger)
}

func runCommittedNotifications(
	ctx context.Context,
	config *pgx.ConnConfig,
	channel string,
	consume func(context.Context, string) error,
	catchUp func(context.Context) error,
	logger *slog.Logger,
) {
	if logger == nil {
		logger = slog.Default()
	}
	if config == nil || consume == nil || catchUp == nil {
		logger.ErrorContext(ctx, "cannot start notification listener: missing configuration or callback", "channel", channel)
		return
	}
	for ctx.Err() == nil {
		err := listenCommittedNotifications(ctx, config, channel, consume, catchUp, logger)
		if ctx.Err() != nil {
			return
		}
		logger.WarnContext(ctx, "listen for committed events", "channel", channel, "reason", classifyBackgroundError(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func listenCommittedNotifications(
	ctx context.Context,
	config *pgx.ConnConfig,
	channel string,
	consume func(context.Context, string) error,
	catchUp func(context.Context) error,
	logger *slog.Logger,
) error {
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := conn.Close(closeCtx); err != nil {
			logger.WarnContext(closeCtx, "close notification listener", "channel", channel, "reason", classifyBackgroundError(err))
		}
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	started := time.Now()
	err = catchUp(ctx)
	logger.DebugContext(ctx, "notification catch-up", "channel", channel, "stage", "dispatching",
		"reason", maintenanceReason(err), "duration_ms", time.Since(started).Milliseconds())
	if err != nil {
		return fmt.Errorf("catch up: %w", err)
	}
	for {
		notification, err := conn.WaitForNotification(ctx)
		if err != nil {
			return fmt.Errorf("wait for notification: %w", err)
		}
		started := time.Now()
		err = consume(ctx, notification.Payload)
		logger.DebugContext(ctx, "notification dispatch", "channel", channel, "stage", "dispatching",
			"reason", maintenanceReason(err), "duration_ms", time.Since(started).Milliseconds())
		if err != nil {
			return err
		}
	}
}
