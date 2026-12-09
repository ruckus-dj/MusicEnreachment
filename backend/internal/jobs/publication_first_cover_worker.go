package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const automaticFirstCoverSettlementTimeout = 10 * time.Second

type automaticFirstCoverPreparer interface {
	PrepareAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs) error
}

type automaticFirstCoverFinisher interface {
	FinishAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs, persistence.AutomaticAlbumJobExecution, bool, persistence.RiverInserter) error
}

type AutomaticAlbumFirstCoverWorker struct {
	river.WorkerDefaults[persistence.AutomaticAlbumFirstCoverArgs]
	preparer automaticFirstCoverPreparer
	finisher automaticFirstCoverFinisher
	river    persistence.RiverInserter
	groups   incomingGroupsRefresher
}

func (worker *AutomaticAlbumFirstCoverWorker) WithIncomingGroupsRefresher(groups incomingGroupsRefresher) *AutomaticAlbumFirstCoverWorker {
	worker.groups = groups
	return worker
}

func NewAutomaticAlbumFirstCoverWorker(preparer automaticFirstCoverPreparer, finisher automaticFirstCoverFinisher, client persistence.RiverInserter) *AutomaticAlbumFirstCoverWorker {
	return &AutomaticAlbumFirstCoverWorker{preparer: preparer, finisher: finisher, river: client}
}

func (*AutomaticAlbumFirstCoverWorker) Timeout(*river.Job[persistence.AutomaticAlbumFirstCoverArgs]) time.Duration {
	return libraryEditionArtworkFrontTimeout + automaticFirstCoverSettlementTimeout
}

func (worker *AutomaticAlbumFirstCoverWorker) Work(ctx context.Context, job *river.Job[persistence.AutomaticAlbumFirstCoverArgs]) error {
	front, cancel := context.WithTimeout(ctx, libraryEditionArtworkFrontTimeout)
	err := worker.preparer.PrepareAutomaticAlbumFirstCover(front, job.Args)
	cancel()
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) {
		if worker.groups != nil {
			if refreshErr := worker.groups.RefreshIfNeeded(ctx); refreshErr != nil && ctx.Err() != nil {
				return ctx.Err()
			}
		}
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	permanent := errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverUnavailable)
	exhausted := err != nil && (permanent || job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts)
	if err != nil && !exhausted {
		return err
	}
	execution := persistence.AutomaticAlbumJobExecution{ID: job.ID, Attempt: job.Attempt, AttemptedAt: job.AttemptedAt}
	settleCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), automaticFirstCoverSettlementTimeout)
	defer stop()
	if finishErr := worker.finisher.FinishAutomaticAlbumFirstCover(settleCtx, job.Args, execution, exhausted, worker.river); finishErr != nil {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	if permanent {
		return river.JobCancel(err)
	}
	return err
}
