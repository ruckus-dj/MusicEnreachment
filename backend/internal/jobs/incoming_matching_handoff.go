package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// RunIncomingMatchingHandoff drains committed grouping and matching work until
// ctx is canceled. Notifications are hints; subscribing before the initial
// drain (also on reconnect) covers commits made with no listener.
func RunIncomingMatchingHandoff(ctx context.Context, config *pgx.ConnConfig, drain func(context.Context) error, logger *slog.Logger) {
	wake := make(chan struct{}, 1)
	listenerDone := make(chan struct{})
	go func() {
		defer close(listenerDone)
		for ctx.Err() == nil {
			err := listenIncomingMatching(ctx, config, wake, logger)
			if ctx.Err() != nil {
				return
			}
			logger.WarnContext(ctx, "listen for incoming matching handoff", "error", err)
			waitForMatchingHandoffRetry(ctx)
		}
	}()
	defer func() { <-listenerDone }()

	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		// Consume the token before draining. Signals that arrive during this
		// pass share a successor token; even the last read cannot swallow one.
		for ctx.Err() == nil {
			if err := drain(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				logger.WarnContext(ctx, "drain incoming matching handoff", "error", err)
				waitForMatchingHandoffRetry(ctx)
				continue
			}
			break
		}
	}
}

func listenIncomingMatching(ctx context.Context, config *pgx.ConnConfig, wake chan<- struct{}, logger *slog.Logger) error {
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := conn.Close(closeCtx); err != nil {
			logger.WarnContext(closeCtx, "close incoming matching listener", "error", err)
		}
	}()

	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{persistence.IncomingMatchingWakeChannel}.Sanitize()); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	signalIncomingMatching(wake)
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return fmt.Errorf("wait for notification: %w", err)
		}
		signalIncomingMatching(wake)
	}
}

func signalIncomingMatching(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

func waitForMatchingHandoffRetry(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
}
