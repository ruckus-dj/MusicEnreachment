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

const automaticFirstCoverSettlementTimeout = 10 * time.Second

type automaticFirstCoverPreparer interface {
	PrepareAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs) error
}

type automaticFirstCoverFinisher interface {
	FinishAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs, persistence.AutomaticAlbumJobExecution, bool, persistence.RiverInserter, *deliverydiagnostic.DeliveryOutput) error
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
	return libraryEditionArtworkFrontTimeout + 2*automaticFirstCoverSettlementTimeout
}

func (*AutomaticAlbumFirstCoverWorker) NextRetry(job *river.Job[persistence.AutomaticAlbumFirstCoverArgs]) time.Time {
	return publicationAutoAlbumRetryAt(job.Attempt)
}

func (worker *AutomaticAlbumFirstCoverWorker) Work(ctx context.Context, job *river.Job[persistence.AutomaticAlbumFirstCoverArgs]) error {
	front, cancel := context.WithTimeout(ctx, libraryEditionArtworkFrontTimeout)
	err := worker.preparer.PrepareAutomaticAlbumFirstCover(front, job.Args)
	cancel()
	if errors.Is(err, persistence.ErrMediaHandoff) || errors.Is(err, persistence.ErrMediaStorage) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A persisted original lease or cooldown is not a failed live cover
	// attempt; in particular, it must not trigger the final-attempt fallback.
	if deferred := snoozeArtworkOriginalClaim(err); deferred != nil {
		return deferred
	}
	if errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) {
		if worker.groups != nil {
			if refreshErr := worker.groups.RefreshIfNeeded(ctx); refreshErr != nil && ctx.Err() != nil {
				return ctx.Err()
			}
		}
		return snoozeDelivery(publicationAutoAlbumTransientSnooze, err)
	}
	finalAttempt := job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts
	var recoveredProviderFailure error
	if finalAttempt && errors.Is(err, service.ErrAutomaticFirstCoverProviderUnresolved) {
		if fallback, ok := worker.preparer.(interface {
			FallbackAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs) error
		}); ok {
			fallbackCtx, stop := context.WithTimeout(ctx, automaticFirstCoverSettlementTimeout)
			originalErr := err
			err = fallback.FallbackAutomaticAlbumFirstCover(fallbackCtx, job.Args)
			stop()
			if err == nil {
				recoveredProviderFailure = originalErr
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	permanent := errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverUnavailable)
	exhausted := err != nil && (permanent || finalAttempt)
	if err != nil && !exhausted {
		return err
	}
	execution := persistence.AutomaticAlbumJobExecution{ID: job.ID, Attempt: job.Attempt, AttemptedAt: job.AttemptedAt}
	settleCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), automaticFirstCoverSettlementTimeout)
	defer stop()
	var diagnostic *deliverydiagnostic.DeliveryOutput
	if recoveredProviderFailure != nil {
		facts := executionFacts(ctx, describeDeliveryCause(recoveredProviderFailure))
		facts.Impact = deliverydiagnostic.ImpactFallback
		diagnostic = &deliverydiagnostic.DeliveryOutput{Facts: facts}
	} else if exhausted {
		facts := executionFacts(ctx, describeDeliveryCause(err))
		facts.Impact = deliverydiagnostic.ImpactFailed
		diagnostic = &deliverydiagnostic.DeliveryOutput{Facts: facts, Cancelled: permanent}
	}
	if finishErr := worker.finisher.FinishAutomaticAlbumFirstCover(settleCtx, job.Args, execution, exhausted, worker.river, diagnostic); finishErr != nil {
		return snoozeDelivery(publicationAutoAlbumTransientSnooze, finishErr)
	}
	if permanent {
		return river.JobCancel(err)
	}
	if recoveredProviderFailure != nil {
		deliverydiagnostic.ReportFailure(ctx, diagnostic.Facts)
	}
	return err
}
