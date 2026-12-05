package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// RunIncomingMatchingHandoff runs the grouping and outbox dispatch pools until
// ctx is canceled. A successful grouping pass wakes dispatch, but never waits
// for it. Subscribing before the initial pass also covers missed notifications.
func RunIncomingMatchingHandoff(
	ctx context.Context,
	config *pgx.ConnConfig,
	grouping *IncomingGroupingPool,
	dispatch func(context.Context) error,
	logger *slog.Logger,
) {
	dispatchWake := make(chan struct{}, 1)
	grouping.mu.Lock()
	grouping.dispatchWake = dispatchWake
	grouping.mu.Unlock()
	var workers sync.WaitGroup
	workers.Go(func() {
		for ctx.Err() == nil {
			err := listenIncomingMatching(ctx, config, func() { grouping.request(true) }, logger)
			if ctx.Err() != nil {
				return
			}
			logger.WarnContext(ctx, "listen for incoming matching handoff", "error", err)
			waitForMatchingHandoffRetry(ctx)
		}
	})
	workers.Go(func() {
		runIncomingMatchingDispatch(ctx, dispatchWake, dispatch, logger, grouping.setDispatchRunning)
	})
	grouping.run(ctx, dispatchWake, logger)
	workers.Wait()
}

func runIncomingMatchingDispatch(
	ctx context.Context,
	wake <-chan struct{},
	dispatch func(context.Context) error,
	logger *slog.Logger,
	onBusy func(bool),
) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		if onBusy != nil {
			onBusy(true)
		}
		// Consume the token before draining. Signals that arrive during this
		// pass share a successor token; even the last read cannot swallow one.
		for ctx.Err() == nil {
			if err := dispatch(ctx); err != nil {
				if ctx.Err() != nil {
					break
				}
				logger.WarnContext(ctx, "dispatch incoming matching handoff", "error", err)
				waitForMatchingHandoffRetry(ctx)
				continue
			}
			break
		}
		if onBusy != nil {
			onBusy(false)
		}
	}
}

func listenIncomingMatching(ctx context.Context, config *pgx.ConnConfig, wake func(), logger *slog.Logger) error {
	return listenHandoffChannel(ctx, config, persistence.IncomingMatchingWakeChannel, "incoming matching", wake, logger)
}

func listenHandoffChannel(ctx context.Context, config *pgx.ConnConfig, channel, name string, wake func(), logger *slog.Logger) error {
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := conn.Close(closeCtx); err != nil {
			logger.WarnContext(closeCtx, "close handoff listener", "handoff", name, "error", err)
		}
	}()

	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	wake()
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return fmt.Errorf("wait for notification: %w", err)
		}
		wake()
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
