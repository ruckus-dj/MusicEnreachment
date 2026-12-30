package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// Keep a changed snapshot retry short but above the scheduler interval.
const incomingMatchingInputsChangedSnooze = 6 * time.Second

type incomingMatchingReconcileWorkerRepository interface {
	ClaimIncomingMatchingReconciliationDeliveryWithOutcome(context.Context, uuid.UUID, int64, int) (int64, persistence.IncomingMatchingReconciliationClaimOutcome, error)
	ReleaseIncomingMatchingReconciliationClaim(context.Context, uuid.UUID, int64, int, int64) (bool, error)
	MarkIncomingMatchingReconciliationComplete(context.Context, uuid.UUID, int64, int, int64) (bool, error)
}

type incomingMatchingReconcileConsumer interface {
	ReconcileCurrent(context.Context, service.IncomingMatchingReconcileDelivery) error
}

type IncomingMatchingReconcileWorker struct {
	river.WorkerDefaults[persistence.IncomingMatchingReconcileJobArgs]
	repository incomingMatchingReconcileWorkerRepository
	consumer   incomingMatchingReconcileConsumer
}

func NewIncomingMatchingReconcileWorker(repository incomingMatchingReconcileWorkerRepository, consumer incomingMatchingReconcileConsumer) *IncomingMatchingReconcileWorker {
	return &IncomingMatchingReconcileWorker{repository: repository, consumer: consumer}
}

func (worker *IncomingMatchingReconcileWorker) Work(ctx context.Context, job *river.Job[persistence.IncomingMatchingReconcileJobArgs]) error {
	if worker == nil || worker.repository == nil || worker.consumer == nil || job == nil || job.Args.EventID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return fmt.Errorf("incoming matching reconciliation worker or job is incomplete")
	}
	epoch, outcome, err := worker.repository.ClaimIncomingMatchingReconciliationDeliveryWithOutcome(ctx, job.Args.EventID, job.ID, job.Attempt)
	if err != nil {
		return err
	}
	switch outcome {
	case persistence.IncomingMatchingReconciliationNotClaimed:
		return nil
	case persistence.IncomingMatchingReconciliationBusy:
		return snoozeDelivery(time.Second, errDeliveryResourceBusy)
	case persistence.IncomingMatchingReconciliationClaimed:
	default:
		return fmt.Errorf("incoming matching reconciliation claim outcome is invalid")
	}
	delivery := service.IncomingMatchingReconcileDelivery{
		EventID: job.Args.EventID, RiverJobID: job.ID, RiverAttempt: job.Attempt, AttemptedAt: job.AttemptedAt, Epoch: epoch,
	}
	// Every durable wake, including source-event wakes, reconciles the live
	// current projection. Source events may describe an older inventory snapshot;
	// they must not admit a run with generation zero when a newer
	// current-generation obligation exists.
	if err := worker.consumer.ReconcileCurrent(ctx, delivery); err != nil {
		var delay time.Duration
		switch {
		case errors.Is(err, service.ErrIncomingMatchingDeliverySettled):
			return nil // Coalescence completed the fence, or a takeover owns it.
		case errors.Is(err, persistence.ErrSecondaryCatalogBusy):
			delay = time.Second
		case errors.Is(err, persistence.ErrIncomingGroupingConflict), errors.Is(err, persistence.ErrIncomingMatchConflict):
			delay = incomingMatchingInputsChangedSnooze
		case errors.Is(err, service.ErrIncomingMatchingReconciliationDeferred):
			delay = time.Minute
		}
		released, releaseErr := worker.releaseClaim(ctx, delivery)
		if delay == 0 {
			return errors.Join(err, releaseErr)
		}
		if releaseErr != nil {
			return releaseErr
		}
		if !released {
			return nil // A takeover already owns the work; do not snooze it.
		}
		// Middleware logs the selected reason with this execution's diagnostic_ref.
		// Preserve infrastructure failures (including SQLSTATE) ahead of domain conflicts.
		if reason := service.IncomingMatchingConflictReason(err); reason != "" &&
			classifyDeliveryCause(err) == "" && deliverydiagnostic.FactsOf(err).Reason == "" {
			err = deliverydiagnostic.WithFacts(err, deliverydiagnostic.Facts{Reason: reason})
		}
		return snoozeDelivery(delay, err)
	}
	completed, err := worker.repository.MarkIncomingMatchingReconciliationComplete(ctx, delivery.EventID, delivery.RiverJobID, delivery.RiverAttempt, delivery.Epoch)
	if err != nil {
		_, releaseErr := worker.releaseClaim(ctx, delivery)
		return errors.Join(fmt.Errorf("complete incoming matching reconciliation: %w", err), releaseErr)
	}
	if !completed {
		return nil // A takeover made this delivery stale; it owns no completion.
	}
	return nil
}

func (worker *IncomingMatchingReconcileWorker) releaseClaim(ctx context.Context, delivery service.IncomingMatchingReconcileDelivery) (bool, error) {
	released, err := worker.repository.ReleaseIncomingMatchingReconciliationClaim(context.WithoutCancel(ctx), delivery.EventID, delivery.RiverJobID, delivery.RiverAttempt, delivery.Epoch)
	if err != nil {
		return false, fmt.Errorf("release incoming matching reconciliation claim: %w", err)
	}
	return released, nil
}

var _ river.Worker[persistence.IncomingMatchingReconcileJobArgs] = (*IncomingMatchingReconcileWorker)(nil)
