package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type CurrentFallbackCalculationWorker struct {
	river.WorkerDefaults[persistence.CurrentFallbackCalculationJobArgs]
	acquisition *service.MatchingAcquisitionService
	publisher   service.CurrentFallbackPublisher
	operations  *service.Operations
}

func NewCurrentFallbackCalculationWorker(acquisition *service.MatchingAcquisitionService, publisher service.CurrentFallbackPublisher, operations *service.Operations) *CurrentFallbackCalculationWorker {
	return &CurrentFallbackCalculationWorker{acquisition: acquisition, publisher: publisher, operations: operations}
}

// One attempt covers both independent graph reads, scoring and settlement.
func (*CurrentFallbackCalculationWorker) Timeout(*river.Job[persistence.CurrentFallbackCalculationJobArgs]) time.Duration {
	return 2 * time.Minute
}

func (worker *CurrentFallbackCalculationWorker) Work(ctx context.Context, job *river.Job[persistence.CurrentFallbackCalculationJobArgs]) error {
	if worker == nil || worker.acquisition == nil || worker.operations == nil || job == nil || job.JobRow == nil ||
		job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("current fallback calculation worker is not configured")
	}
	changed, err := worker.acquisition.WorkCurrentFallbackCalculation(ctx, worker.publisher, job.Args.OperationID, job.ID, job.Attempt)
	if changed {
		worker.operations.Notify(job.Args.OperationID)
	}
	return err
}
