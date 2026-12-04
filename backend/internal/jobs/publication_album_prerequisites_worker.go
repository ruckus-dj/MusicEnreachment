package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type automaticAlbumLyricsPreparer interface {
	PrepareAutomaticAlbumLyrics(context.Context, persistence.AutomaticAlbumLyricsArgs, persistence.AutomaticAlbumJobExecution) error
}

type automaticAlbumLyricsFailureRecorder interface {
	FailAutomaticAlbumLyrics(context.Context, persistence.AutomaticAlbumLyricsArgs, persistence.AutomaticAlbumJobExecution) error
}

type AutomaticAlbumLyricsWorker struct {
	river.WorkerDefaults[persistence.AutomaticAlbumLyricsArgs]
	preparer automaticAlbumLyricsPreparer
	failures automaticAlbumLyricsFailureRecorder
}

func NewAutomaticAlbumLyricsWorker(preparer automaticAlbumLyricsPreparer, failures automaticAlbumLyricsFailureRecorder) *AutomaticAlbumLyricsWorker {
	return &AutomaticAlbumLyricsWorker{preparer: preparer, failures: failures}
}

func (worker *AutomaticAlbumLyricsWorker) Work(ctx context.Context, job *river.Job[persistence.AutomaticAlbumLyricsArgs]) error {
	execution := persistence.AutomaticAlbumJobExecution{ID: job.ID, Attempt: job.Attempt, AttemptedAt: job.AttemptedAt}
	err := worker.preparer.PrepareAutomaticAlbumLyrics(ctx, job.Args, execution)
	if err == nil || ctx.Err() != nil || job.MaxAttempts < 1 || job.Attempt < job.MaxAttempts {
		return err
	}
	if err := worker.failures.FailAutomaticAlbumLyrics(ctx, job.Args, execution); err != nil {
		// Do not exhaust the only delivery before its terminal outcome is durable.
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	return err
}

type automaticAlbumPositionAdmitter interface {
	AdmitAutomaticAlbumPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) error
}

type automaticAlbumPositionCompleter interface {
	CompleteAutomaticAlbumReadyPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution, bool) error
}

type AutomaticAlbumPositionWorker struct {
	river.WorkerDefaults[persistence.AutomaticAlbumPositionArgs]
	positions automaticAlbumPositionAdmitter
	completer automaticAlbumPositionCompleter
	groups    incomingGroupsRefresher
}

func NewAutomaticAlbumPositionWorker(positions automaticAlbumPositionAdmitter, completer automaticAlbumPositionCompleter, groups incomingGroupsRefresher) *AutomaticAlbumPositionWorker {
	return &AutomaticAlbumPositionWorker{positions: positions, completer: completer, groups: groups}
}

func (worker *AutomaticAlbumPositionWorker) Work(ctx context.Context, job *river.Job[persistence.AutomaticAlbumPositionArgs]) error {
	execution := persistence.AutomaticAlbumJobExecution{ID: job.ID, Attempt: job.Attempt, AttemptedAt: job.AttemptedAt}
	err := worker.positions.AdmitAutomaticAlbumPosition(ctx, job.Args, execution)
	if errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) {
		if worker.groups == nil {
			return river.JobSnooze(time.Second)
		}
		if err = worker.groups.RefreshIfNeeded(ctx); err == nil {
			return river.JobSnooze(time.Second)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, persistence.ErrPublicationAdmissionConflict) ||
		errors.Is(err, persistence.ErrPublicationPositionNotFound) ||
		errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale) ||
		errors.Is(err, persistence.ErrPublicationAlbumEditionChanged) {
		// The position is no longer authorized by this source/edition grant.
		err = nil
	}
	if err != nil && (job.MaxAttempts < 1 || job.Attempt < job.MaxAttempts) {
		return err
	}
	if errors.Is(err, service.ErrPublicationAlbumCoverChanged) ||
		errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged) ||
		errors.Is(err, service.ErrProviderArtworkPending) {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	if completeErr := worker.completer.CompleteAutomaticAlbumReadyPosition(ctx, job.Args, execution, err != nil); completeErr != nil {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	return err
}
