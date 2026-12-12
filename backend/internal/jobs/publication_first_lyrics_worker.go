package jobs

import (
	"context"
	"errors"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"time"
)

type automaticAlbumFirstLyricsPreparer interface {
	PrepareAutomaticAlbumFirstLyrics(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.AutomaticAlbumJobExecution) error
	ExhaustAutomaticAlbumFirstLyrics(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.AutomaticAlbumJobExecution) error
}

// AutomaticAlbumFirstLyricsWorker writes exact provider facts. Neither an
// exhausted job nor its job identity can resolve lyrics or settle an album.
type AutomaticAlbumFirstLyricsWorker struct {
	river.WorkerDefaults[persistence.AutomaticAlbumFirstLyricsArgs]
	preparer automaticAlbumFirstLyricsPreparer
}

func NewAutomaticAlbumFirstLyricsWorker(preparer automaticAlbumFirstLyricsPreparer) *AutomaticAlbumFirstLyricsWorker {
	return &AutomaticAlbumFirstLyricsWorker{preparer: preparer}
}

func (worker *AutomaticAlbumFirstLyricsWorker) Work(ctx context.Context, job *river.Job[persistence.AutomaticAlbumFirstLyricsArgs]) error {
	execution := persistence.AutomaticAlbumJobExecution{ID: job.ID, Attempt: job.Attempt, AttemptedAt: job.AttemptedAt}
	err := worker.preparer.PrepareAutomaticAlbumFirstLyrics(ctx, job.Args, execution)
	if ctx.Err() == nil && (errors.Is(err, service.ErrAutomaticAlbumCurrentSourcePending) ||
		errors.Is(err, service.ErrAutomaticAlbumCurrentPositionBusy) ||
		errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale) ||
		errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh)) {
		return snoozeDelivery(publicationAutoAlbumTransientSnooze, err)
	}
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) && job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
		settlement, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if settleErr := worker.preparer.ExhaustAutomaticAlbumFirstLyrics(settlement, job.Args, execution); settleErr != nil {
			// Do not consume the last delivery until terminal evidence and its
			// wake are durable.
			return snoozeDelivery(publicationAutoAlbumTransientSnooze, settleErr)
		}
	}
	return err
}
