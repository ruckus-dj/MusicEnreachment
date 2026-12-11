package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationUpdateWake struct {
	epoch, position uuid.UUID
}

// RunPublicationReconciliationListener wakes independent positions without
// holding the notification connection during planning. A bounded local queue
// only accelerates durable work; reconnect, overflow and periodic catch-up all
// read the obligations from the database, never from lost notifications.
func RunPublicationReconciliationListener(
	ctx context.Context,
	config *pgx.ConnConfig,
	dispatch func(context.Context, uuid.UUID, uuid.UUID) error,
	catchUp func(context.Context) error,
	logger *slog.Logger,
) {
	if logger == nil {
		logger = slog.Default()
	}
	if config == nil || dispatch == nil || catchUp == nil {
		logger.ErrorContext(ctx, "cannot start publication update listener: missing configuration or callback")
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	wakes := make(chan publicationUpdateWake, 128)
	rescan := make(chan struct{}, 1)
	var claimsMu sync.Mutex
	claims := make(map[publicationUpdateWake]bool) // true = another wake arrived while claimed
	requestCatchup := func() {
		select {
		case rescan <- struct{}{}:
		default:
		}
	}
	submit := func(wake publicationUpdateWake) {
		claimsMu.Lock()
		defer claimsMu.Unlock()
		if _, exists := claims[wake]; exists {
			claims[wake] = true
			return
		}
		select {
		case wakes <- wake:
			claims[wake] = false
		default:
			requestCatchup()
		}
	}
	finish := func(wake publicationUpdateWake) {
		claimsMu.Lock()
		defer claimsMu.Unlock()
		if claims[wake] {
			select {
			case wakes <- wake:
				claims[wake] = false
				return
			default:
				requestCatchup()
			}
		}
		delete(claims, wake)
	}
	for range 4 {
		workers.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case wake := <-wakes:
					started := time.Now()
					err := dispatch(ctx, wake.epoch, wake.position)
					if ctx.Err() == nil {
						level := slog.LevelDebug
						if err != nil {
							level = slog.LevelWarn
						}
						logger.Log(ctx, level, "publication update wake",
							"output_epoch", wake.epoch, "position_id", wake.position, "stage", "dispatch",
							"reason", maintenanceReason(err), "duration_ms", time.Since(started).Milliseconds())
					}
					finish(wake)
				}
			}
		})
	}
	workers.Go(func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-rescan:
			case <-ticker.C:
			}
			started := time.Now()
			err := catchUp(ctx)
			if ctx.Err() == nil {
				level := slog.LevelDebug
				if err != nil {
					level = slog.LevelWarn
				}
				logger.Log(ctx, level, "publication update wake",
					"stage", "catch_up", "reason", maintenanceReason(err), "duration_ms", time.Since(started).Milliseconds())
			}
		}
	})
	runCommittedNotifications(ctx, config, persistence.PublicationReconciliationWakeChannel, func(ctx context.Context, payload string) error {
		left, right, ok := strings.Cut(payload, ":")
		epoch, epochErr := uuid.Parse(left)
		position, positionErr := uuid.Parse(right)
		if !ok || epochErr != nil || positionErr != nil || epoch == uuid.Nil || position == uuid.Nil {
			return fmt.Errorf("invalid publication reconciliation wake identity")
		}
		submit(publicationUpdateWake{epoch: epoch, position: position})
		return nil
	}, func(context.Context) error {
		requestCatchup()
		return nil
	}, logger)
}
