package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// Most cooldowns fit in a single delivery. An unusually long one parks only
// the active job, before River could rescue it as stuck.
const publicationAssetWaitBudget = 4 * time.Minute

type publicationAssetsPreparer interface {
	PreparePublicationAssets(context.Context, uuid.UUID, int64, int) error
}

// PublicationAssetWorker resolves assets without occupying the publication pool.
type PublicationAssetWorker struct {
	river.WorkerDefaults[publication.AssetsArgs]
	preparer   publicationAssetsPreparer
	operations publicationOperationNotifier
}

func NewPublicationAssetWorker(preparer publicationAssetsPreparer, operations publicationOperationNotifier) *PublicationAssetWorker {
	return &PublicationAssetWorker{preparer: preparer, operations: operations}
}

func (*PublicationAssetWorker) Timeout(*river.Job[publication.AssetsArgs]) time.Duration {
	return publicationAssetWaitBudget + time.Minute
}

func (worker *PublicationAssetWorker) Work(ctx context.Context, job *river.Job[publication.AssetsArgs]) error {
	if worker == nil || worker.preparer == nil || job == nil || job.JobRow == nil ||
		job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("publication asset worker or delivery identity is incomplete")
	}
	if job.State == rivertype.JobStateRunning && (job.AttemptedAt == nil || job.AttemptedAt.IsZero()) {
		return errors.New("publication asset River execution timestamp is missing")
	}
	if job.AttemptedAt != nil {
		ctx = deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
			JobID: job.ID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt,
		})
	}
	workCtx, cancel := context.WithTimeout(ctx, publicationAssetWaitBudget)
	defer cancel()
	if err := worker.preparer.PreparePublicationAssets(workCtx, job.Args.OperationID, job.ID, job.Attempt); err != nil {
		if ctx.Err() == nil && errors.Is(workCtx.Err(), context.DeadlineExceeded) {
			return snoozeDelivery(time.Second, workCtx.Err())
		}
		if errors.Is(err, persistence.ErrPublicationAssetInputsChanged) {
			return snoozeDelivery(time.Second, err)
		}
		if errors.Is(err, persistence.ErrPublicationAssetPreparationConflict) {
			return river.JobCancel(err)
		}
		return fmt.Errorf("prepare publication assets: %w", err)
	}
	if worker.operations != nil {
		worker.operations.Notify(job.Args.OperationID)
	}
	return nil
}
