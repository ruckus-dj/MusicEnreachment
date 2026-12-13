package app

import (
	"context"
	"log/slog"
	"time"
)

func runPublicationWorkspaceCleanupPass(
	ctx context.Context, logger *slog.Logger, sweep func(context.Context) error, reason string,
) {
	started := time.Now()
	passCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := sweep(passCtx); err != nil && ctx.Err() == nil {
		logger.WarnContext(ctx, "sweep staged work", "stage", "cleaning_up",
			"reason", reason, "duration_ms", time.Since(started).Milliseconds())
	}
}

func runPublicationWorkspaceCleanup(ctx context.Context, ticks <-chan time.Time, sweep func(context.Context)) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok || ctx.Err() != nil {
				return
			}
			sweep(ctx)
		}
	}
}
