package jobs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// PublicationDeliveryExecutor owns the complete guarded execution lifecycle.
// A final RefusedBeforeMutation must mean a quiescent refusal with no native
// install left to reconcile.
type PublicationDeliveryExecutor interface {
	ExecutePublicationDelivery(context.Context, uuid.UUID, int64, int) error
}

// PublicationPreparationDeliveryExecutor is an optional extension for the
// first-audio preparation stage. Existing executors and test callbacks remain
// valid; jobs routed to preparation require the extension at delivery time.
type PublicationPreparationDeliveryExecutor interface {
	ExecutePublicationPreparationDelivery(context.Context, uuid.UUID, int64, int) error
}

type publicationOperationNotifier interface {
	Notify(uuid.UUID)
}

// PublicationWorker dispatches the source-free River identity to the service
// executor, which owns settlement and decides whether contention can be retried.
type PublicationWorker struct {
	river.WorkerDefaults[publication.TrackArgs]
	executor   PublicationDeliveryExecutor
	operations publicationOperationNotifier
}

func NewPublicationWorker(executor PublicationDeliveryExecutor, operations publicationOperationNotifier) *PublicationWorker {
	return &PublicationWorker{executor: executor, operations: operations}
}

// Preparation includes source copying, waiting for a shared subprocess slot,
// transcoding, metadata writes and verification. A one-minute deadline can
// repeatedly interrupt the same large input before the private handoff.
func (*PublicationWorker) Timeout(job *river.Job[publication.TrackArgs]) time.Duration {
	if job != nil && job.JobRow != nil && job.Queue == publication.PreparationQueue {
		return 15 * time.Minute
	}
	return 0 // Keep the client timeout for installation and recovery.
}

func (worker *PublicationWorker) Work(ctx context.Context, job *river.Job[publication.TrackArgs]) error {
	if worker == nil || worker.executor == nil || job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("publication worker or delivery identity is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.State == rivertype.JobStateRunning && (job.AttemptedAt == nil || job.AttemptedAt.IsZero()) {
		return errors.New("publication River execution timestamp is missing")
	}
	if job.AttemptedAt != nil {
		ctx = deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
			JobID: job.ID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt,
		})
	}
	var err error
	if job.Queue == publication.PreparationQueue {
		preparation, ok := worker.executor.(PublicationPreparationDeliveryExecutor)
		if !ok {
			return errors.New("publication preparation executor is unavailable")
		}
		err = preparation.ExecutePublicationPreparationDelivery(ctx, job.Args.OperationID, job.ID, job.Attempt)
	} else {
		err = worker.executor.ExecutePublicationDelivery(ctx, job.Args.OperationID, job.ID, job.Attempt)
	}
	if worker.operations != nil {
		worker.operations.Notify(job.Args.OperationID)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			// Keep the original diagnostic, but let River recognize interruption
			// (including a soft stop) even when the executor returned another cause.
			err = errors.Join(err, ctxErr)
		}
		interrupted := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
		// Only the executor's standalone proof of claim return allows a short
		// retry, not a contention cause nested in a joined cleanup failure.
		if _, retry := err.(*service.CurrentFirstPublicationRetryError); retry &&
			job.Queue == publication.PreparationQueue && !interrupted {
			delay := time.Second + rand.N(time.Second)
			return filedecision.WithKind(snoozeDelivery(delay, err), filedecision.TemporaryFailure)
		}

		var snooze *river.JobSnoozeError
		var cancelled *river.JobCancelError
		hasSnooze, hasCancel := errors.As(err, &snooze), errors.As(err, &cancelled)
		kind := filedecision.KindOf(err)
		// A recovery decision outside the control instruction supersedes it.
		// In the opposite order, an explicit Cancel can park a delivery for
		// manual recovery: don't mistake its reason for a newer disposition.
		recovery := kind == filedecision.RecoveryRequired
		if recovery && hasCancel {
			recovery = filedecision.KindBefore(err, func(cause error) bool { return cause == cancelled }) == filedecision.RecoveryRequired
		}
		if (hasSnooze || hasCancel) && (interrupted || recovery) {
			err = filedecision.WithKind(publicationDeliveryFailure{err}, kind)
			return fmt.Errorf("execute publication delivery: %w", err)
		}
		if hasSnooze {
			if job.Queue == publication.PreparationQueue && job.AttemptedAt != nil &&
				errors.Is(err, service.ErrPublicationStagingBusy) && !errors.Is(err, service.ErrPublicationStagingQuotaLocked) &&
				!errors.Is(err, service.ErrPublicationStagingWriterBusy) && !hasCancel && kind == filedecision.Wait {
				// River commits this marker together with the snooze. An old
				// marker must not accelerate a later unrelated retry.
				if river.MetadataSet(ctx, "staging_capacity_us", job.AttemptedAt.UnixMicro()) == nil {
					return filedecision.WithKind(snoozeDelivery(30*time.Second, err), kind)
				}
			}
			if kind != 0 {
				return err
			}
			return filedecision.WithKind(err, filedecision.Wait)
		}
		if hasCancel {
			return err
		}
		if !interrupted {
			switch kind {
			case filedecision.RefusedBeforeMutation:
				return river.JobCancel(err)
			case filedecision.CompletedCleanupOutstanding:
				// The executor owns cleanup diagnostics. Do not replay a completed publication.
				return nil
			}
		}
		return fmt.Errorf("execute publication delivery: %w", err)
	}
	return nil
}

// publicationDeliveryFailure retains cause identity for interruption checks
// without unwrapping to a River instruction that's no longer valid.
type publicationDeliveryFailure struct{ error }

func (failure publicationDeliveryFailure) Is(target error) bool {
	return errors.Is(failure.error, target)
}
