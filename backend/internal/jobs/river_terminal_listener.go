package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
)

const riverTerminalChannel = "river_terminal"

// This is a backstop for writes outside the application driver and for the
// small commit-to-wake window of River's autocommit writes, not a work queue.
const missedRiverWakeInterval = time.Minute

func terminalRiverState(state rivertype.JobState) bool {
	return state == rivertype.JobStateCompleted || state == rivertype.JobStateCancelled || state == rivertype.JobStateDiscarded
}

func ownsTerminalWake(job *rivertype.JobRow, deleted bool) bool {
	if !deleted && slices.Contains(job.Tags, "melotrove-tool-installation") {
		return true
	}
	switch job.Kind {
	case "scan_source_v1", "analyze_source_v1", "publication_auto_album_v1",
		"automatic_album_first_lyrics_v1", "automatic_album_first_cover_v1", "automatic_album_position_v1",
		"publish_track_v1", "prepare_publication_assets_v1", "prepare_publication_lyrics_v1",
		"library_edition_artwork_v1", "library_artist_photo_v1", "publication_source_cleanup_request_v1",
		"cleanup_publication_sources_v1", "retry_publication_sources_v1", "cleanup_source_analysis_artifacts_v1",
		"incoming_matching_reconcile_v1", "matching_evaluation_v1", "matching_artist_calculation_v1", "matching_fallback_calculation_v1", "matching_apply_v1",
		"matching_local_recheck_due_v1", "matching_local_recheck_fetch_v1", "matching_local_recheck_settlement_v1",
		"musicbrainz_catalog_entity_v1", "musicbrainz_artist_card_v1", "musicbrainz_ttl_fetch_v1",
		"provider_fetch_v1", "genre_catalog_refresh_v1", "operation_v1":
		return true
	case "source_analysis_root_wake_v1":
		return deleted || job.State != rivertype.JobStateCompleted
	case "matching_recheck_moved_finalize_v1", "obsolete_publication_output_cleanup_v1", "delete_library_v1":
		return deleted
	default:
		return false
	}
}

// RunRiverTerminalListener subscribes before catchUp on every connection and
// also runs catchUp at a low cadence while connected. Both callbacks must be
// repeatable: catch-up covers lost wakes and failed individual recovery.
func RunRiverTerminalListener(
	ctx context.Context,
	config *pgx.ConnConfig,
	recoverOne func(context.Context, int64) error,
	catchUp func(context.Context) error,
	logger *slog.Logger,
) {
	runCommittedNotificationsWithRecovery(ctx, config, riverTerminalChannel, func(ctx context.Context, payload string) error {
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
	}, catchUp, logger, missedRiverWakeInterval)
}

func runCommittedNotifications(
	ctx context.Context,
	config *pgx.ConnConfig,
	channel string,
	consume func(context.Context, string) error,
	catchUp func(context.Context) error,
	logger *slog.Logger,
) {
	runCommittedNotificationsWithRecovery(ctx, config, channel, consume, catchUp, logger, 0)
}

func runCommittedNotificationsWithRecovery(
	ctx context.Context,
	config *pgx.ConnConfig,
	channel string,
	consume func(context.Context, string) error,
	catchUp func(context.Context) error,
	logger *slog.Logger,
	recoveryInterval time.Duration,
) {
	if logger == nil {
		logger = slog.Default()
	}
	if config == nil || consume == nil || catchUp == nil {
		logger.ErrorContext(ctx, "cannot start notification listener: missing configuration or callback", "channel", channel)
		return
	}
	for ctx.Err() == nil {
		err := listenCommittedNotifications(ctx, config, channel, consume, catchUp, logger, recoveryInterval)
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
	recoveryInterval time.Duration,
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
	var nextRecovery time.Time
	for {
		if nextRecovery.IsZero() || (recoveryInterval > 0 && !time.Now().Before(nextRecovery)) {
			started := time.Now()
			err := catchUp(ctx)
			logger.DebugContext(ctx, "notification catch-up", "channel", channel, "stage", "dispatching",
				"reason", maintenanceReason(err), "duration_ms", time.Since(started).Milliseconds())
			if err != nil {
				return fmt.Errorf("catch up: %w", err)
			}
			nextRecovery = time.Now().Add(recoveryInterval)
		}
		waitCtx := ctx
		cancelWait := func() {}
		if recoveryInterval > 0 {
			waitCtx, cancelWait = context.WithDeadline(ctx, nextRecovery)
		}
		notification, err := conn.WaitForNotification(waitCtx)
		recoverDue := waitCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		cancelWait()
		if err != nil && recoverDue {
			continue
		}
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
