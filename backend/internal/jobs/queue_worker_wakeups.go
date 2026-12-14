package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// StartQueueWorkerWakeups restores completion-triggered fetching for queues
// whose effective limit is below River's producer limit. River's stock
// producer only does that itself when a fetch fills every static slot.
// Events are best-effort and coalesced; stock polling still recovers lost wakes.
func StartQueueWorkerWakeups(
	ctx context.Context,
	client *river.Client[*sql.Tx],
	limits *QueueWorkerLimits,
	logger *slog.Logger,
	positions *persistence.SetupManagerRepository,
) func() {
	events, unsubscribe := client.Subscribe(
		river.EventKindJobCompleted, river.EventKindJobFailed, river.EventKindJobCancelled,
		river.EventKindJobSnoozed, river.EventKindJobInterrupted,
	)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer unsubscribe()
		executor := client.Driver().GetExecutor()
		payloadByQueue := make(map[string]string, len(limits.backlogged))
		for queue := range limits.backlogged {
			// The River producer uses the same channel and payload for insert wakes.
			data, _ := json.Marshal(struct {
				Queue string `json:"queue"`
			}{Queue: queue})
			payloadByQueue[queue] = string(data)
		}
		pending := make(map[string]struct{}, len(payloadByQueue))
		timer := time.NewTimer(time.Hour)
		timer.Stop()
		defer timer.Stop()
		var flush <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case event, open := <-events:
				if !open {
					return
				}
				logDeliverySettlement(ctx, logger, event)
				if positions != nil && event.Kind == river.EventKindJobSnoozed && event.Job.Kind == (persistence.AutomaticAlbumPositionArgs{}).Kind() {
					// Release can commit before River has persisted the snooze.
					// Recheck after settlement; the marker fences unrelated waits.
					checkCtx, stop := context.WithTimeout(ctx, time.Second)
					err := positions.WakePublicationPositionWaitForJob(checkCtx, event.Job.ID)
					stop()
					if err != nil && ctx.Err() == nil {
						logger.WarnContext(ctx, "recheck snoozed publication position", "reason", classifyBackgroundError(err))
					}
				}
				if flag := limits.backlogged[event.Job.Queue]; flag != nil && flag.Load() {
					pending[event.Job.Queue] = struct{}{}
					if flush == nil {
						timer.Reset(25 * time.Millisecond)
						flush = timer.C
					}
				}
			case <-flush:
				flush = nil
				payloads := make([]string, 0, len(pending))
				for queue := range pending {
					payloads = append(payloads, payloadByQueue[queue])
				}
				clear(pending)
				notifyCtx, stopNotify := context.WithTimeout(ctx, time.Second)
				err := executor.NotifyMany(notifyCtx, &riverdriver.NotifyManyParams{
					Schema: client.Schema(), Topic: "river_insert", Payload: payloads,
				})
				stopNotify()
				if err != nil && ctx.Err() == nil {
					logger.WarnContext(ctx, "wake River queues after delivery completion", "reason", classifyBackgroundError(err))
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
