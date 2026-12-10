package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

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
	if errors.Is(err, librarymetadata.ErrPrimaryArtistRequired) {
		if blocker, ok := worker.completer.(interface {
			BlockAutomaticAlbumPositionForPrimaryArtist(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) error
		}); ok {
			if err := blocker.BlockAutomaticAlbumPositionForPrimaryArtist(ctx, job.Args, execution); err != nil {
				return river.JobSnooze(publicationAutoAlbumTransientSnooze)
			}
			return river.JobCancel(err)
		}
	}
	if errors.Is(err, service.ErrAutomaticAlbumCurrentSourcePending) || errors.Is(err, service.ErrAutomaticAlbumCurrentPositionBusy) {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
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
	if errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged) ||
		errors.Is(err, service.ErrAutomaticAlbumCurrentInputsChanged) ||
		errors.Is(err, service.ErrProviderArtworkPending) {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	if completeErr := worker.completer.CompleteAutomaticAlbumReadyPosition(ctx, job.Args, execution, err != nil); completeErr != nil {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	return err
}
