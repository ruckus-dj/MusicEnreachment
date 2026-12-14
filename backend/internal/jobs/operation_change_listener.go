package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// RunOperationChangeListener relays committed operation, River and read-model
// changes. Notifications carry no snapshot data; clients re-read over HTTP.
func RunOperationChangeListener(
	ctx context.Context,
	config *pgx.ConnConfig,
	operations *service.Operations,
	pipeline *service.OperationsPipeline,
	dataChanges *service.DataChanges,
	logger *slog.Logger,
) {
	if config == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	wake := func(id uuid.UUID, pipelineOnly bool) {
		if !pipelineOnly && operations != nil {
			operations.Notify(id)
		}
		if pipeline != nil {
			pipeline.Notify()
		}
	}
	for ctx.Err() == nil {
		err := listenOperationChanges(ctx, config, wake, dataChanges, logger)
		if ctx.Err() != nil {
			return
		}
		logger.WarnContext(ctx, "listen for operation changes", "reason", classifyBackgroundError(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func listenOperationChanges(
	ctx context.Context,
	config *pgx.ConnConfig,
	wake func(uuid.UUID, bool),
	dataChanges *service.DataChanges,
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
			logger.WarnContext(closeCtx, "close operation change listener", "reason", classifyBackgroundError(err))
		}
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{persistence.OperationChangeChannel}.Sanitize()); err != nil {
		return fmt.Errorf("subscribe to operation changes: %w", err)
	}
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{persistence.PipelineChangeChannel}.Sanitize()); err != nil {
		return fmt.Errorf("subscribe to pipeline changes: %w", err)
	}
	if dataChanges != nil {
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{persistence.DataChangeChannel}.Sanitize()); err != nil {
			return fmt.Errorf("subscribe to data changes: %w", err)
		}
		dataChanges.Reset()
	}
	// Cover changes committed before LISTEN completed. An unknown ID wakes only
	// the shared streams.
	wake(uuid.Nil, false)
	nextRecovery := time.Now().Add(missedRiverWakeInterval)
	for {
		if !time.Now().Before(nextRecovery) {
			// Cover River writes that committed without a notification.
			wake(uuid.Nil, false)
			nextRecovery = time.Now().Add(missedRiverWakeInterval)
		}
		waitCtx, cancel := context.WithDeadline(ctx, nextRecovery)
		notification, err := conn.WaitForNotification(waitCtx)
		recoverDue := waitCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		cancel()
		if err != nil && recoverDue {
			continue
		}
		if err != nil {
			return fmt.Errorf("wait for notification: %w", err)
		}
		switch notification.Channel {
		case persistence.PipelineChangeChannel:
			wake(uuid.Nil, true)
		case persistence.DataChangeChannel:
			if dataChanges != nil {
				dataChanges.PublishNotification(notification.Payload)
			}
		case persistence.OperationChangeChannel:
			id, parseErr := uuid.Parse(notification.Payload)
			if parseErr != nil {
				id = uuid.Nil
			}
			wake(id, false)
		}
	}
}
