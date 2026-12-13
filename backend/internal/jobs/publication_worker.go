package jobs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// PublicationDeliveryExecutor owns the complete guarded execution lifecycle.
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

func (worker *PublicationWorker) Work(ctx context.Context, job *river.Job[publication.TrackArgs]) error {
	if worker == nil || worker.executor == nil || job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("publication worker or delivery identity is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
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
		// Only the executor's standalone proof of claim return allows a short
		// retry, not a contention cause nested in a joined cleanup failure.
		if _, retry := err.(*service.CurrentFirstPublicationRetryError); retry &&
			job.Queue == publication.PreparationQueue && ctx.Err() == nil {
			delay := time.Second + rand.N(time.Second)
			return filedecision.WithKind(snoozeDelivery(delay, err), filedecision.TemporaryFailure)
		}
		// Keep the executor's deliberate wait and its original River instruction.
		var snooze *river.JobSnoozeError
		if errors.As(err, &snooze) {
			if filedecision.KindOf(err) != 0 {
				return err
			}
			return filedecision.WithKind(err, filedecision.Wait)
		}
		return fmt.Errorf("execute publication delivery: %w", err)
	}
	return nil
}
