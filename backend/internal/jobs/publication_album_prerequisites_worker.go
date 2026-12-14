package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type automaticAlbumPositionAdmitter interface {
	AdmitAutomaticAlbumPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) error
}

type automaticAlbumPositionCompleter interface {
	CompleteAutomaticAlbumReadyPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution, bool, *deliverydiagnostic.Facts) error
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
			return snoozeDelivery(time.Second, err)
		}
		if err = worker.groups.RefreshIfNeeded(ctx); err == nil {
			return snoozeDelivery(time.Second, persistence.ErrMatchingTargetNeedsRefresh)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, service.ErrAutomaticAlbumCurrentPositionBusy) {
		if job.AttemptedAt != nil {
			// River persists this marker atomically with the snooze. Without a
			// marker the fallback still runs, but cannot be advanced by a wake.
			_ = river.MetadataSet(ctx, persistence.PublicationPositionWaitMetadata, job.AttemptedAt.UnixMicro())
		}
		return snoozeDelivery(time.Minute, err)
	}
	if errors.Is(err, service.ErrAutomaticAlbumCurrentSourcePending) {
		return snoozeDelivery(publicationAutoAlbumTransientSnooze, err)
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
		return snoozeDelivery(publicationAutoAlbumTransientSnooze, err)
	}
	var diagnostic *deliverydiagnostic.Facts
	if err != nil {
		facts, _ := safeDeliveryError(ctx, err)
		diagnostic = &facts
	}
	if completeErr := worker.completer.CompleteAutomaticAlbumReadyPosition(ctx, job.Args, execution, err != nil, diagnostic); completeErr != nil {
		return snoozeDelivery(publicationAutoAlbumTransientSnooze, completeErr)
	}
	return err
}
