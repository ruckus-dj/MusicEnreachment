package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type matchingRecheckMovedFinalizer interface {
	FinalizeMatchingRecheckMovedOutputSet(context.Context, uuid.UUID, uuid.UUID) error
}

type MatchingRecheckMovedFinalizeWorker struct {
	river.WorkerDefaults[persistence.MatchingRecheckMovedFinalizeArgs]
	finalizer matchingRecheckMovedFinalizer
}

func NewMatchingRecheckMovedFinalizeWorker(finalizer matchingRecheckMovedFinalizer) *MatchingRecheckMovedFinalizeWorker {
	return &MatchingRecheckMovedFinalizeWorker{finalizer: finalizer}
}

func (*MatchingRecheckMovedFinalizeWorker) Timeout(*river.Job[persistence.MatchingRecheckMovedFinalizeArgs]) time.Duration {
	return 10 * time.Minute
}

func (worker *MatchingRecheckMovedFinalizeWorker) Work(ctx context.Context, job *river.Job[persistence.MatchingRecheckMovedFinalizeArgs]) error {
	if worker == nil || worker.finalizer == nil || job == nil {
		return fmt.Errorf("matching recheck moved finalizer is unavailable")
	}
	err := worker.finalizer.FinalizeMatchingRecheckMovedOutputSet(ctx, job.Args.RecheckID, job.Args.OutputEpoch)
	if errors.Is(err, persistence.ErrMatchingRecheckMovedOutputPending) {
		return snoozeDelivery(time.Minute, err)
	}
	return err
}

var _ river.Worker[persistence.MatchingRecheckMovedFinalizeArgs] = (*MatchingRecheckMovedFinalizeWorker)(nil)
