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

type libraryDeletionDeliveryExecutor interface {
	ExecuteDelivery(context.Context, uuid.UUID, int64, int) error
	DeliveryFailureWasRecorded(context.Context, uuid.UUID, int64) (bool, error)
}

type operationNotifier interface {
	Notify(uuid.UUID)
}

// LibraryDeletionWorker dispatches only the durable operation identity. The
// service owns delivery fencing, filesystem mutation, and recovery authority.
type LibraryDeletionWorker struct {
	river.WorkerDefaults[persistence.LibraryDeletionOperationArgs]
	executor   libraryDeletionDeliveryExecutor
	operations operationNotifier
}

func NewLibraryDeletionWorker(executor libraryDeletionDeliveryExecutor, operations operationNotifier) *LibraryDeletionWorker {
	return &LibraryDeletionWorker{executor: executor, operations: operations}
}

func (worker *LibraryDeletionWorker) Work(ctx context.Context, job *river.Job[persistence.LibraryDeletionOperationArgs]) error {
	if worker == nil || worker.executor == nil || ctx == nil || job == nil || job.JobRow == nil ||
		job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("library deletion worker or delivery identity is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	started := time.Now()
	executeErr := worker.executor.ExecuteDelivery(ctx, job.Args.OperationID, job.ID, job.Attempt)
	if worker.operations != nil {
		worker.operations.Notify(job.Args.OperationID)
	}
	if executeErr == nil {
		logMaintenanceStage(ctx, "library deletion", job.Args.OperationID, job.ID, job.Attempt, "delete", started, nil)
		return nil
	}
	handled, lookupErr := worker.executor.DeliveryFailureWasRecorded(ctx, job.Args.OperationID, job.ID)
	if lookupErr != nil {
		logMaintenanceOutcome(ctx, "library deletion", job.Args.OperationID, job.ID, job.Attempt, "delete", started, "failure_state_unavailable", true)
		// Keep execution primary: a failed acknowledgement lookup does not
		// reclassify what happened in the file action.
		return maintenanceDeliveryError{"read library deletion failure outcome", errors.Join(executeErr, lookupErr)}
	}
	if handled {
		logMaintenanceOutcome(ctx, "library deletion", job.Args.OperationID, job.ID, job.Attempt, "delete", started, "explicit_recovery_required", true)
		return nil
	}
	logMaintenanceStage(ctx, "library deletion", job.Args.OperationID, job.ID, job.Attempt, "delete", started, executeErr)
	return maintenanceDeliveryError{"execute library deletion delivery", executeErr}
}

var _ river.Worker[persistence.LibraryDeletionOperationArgs] = (*LibraryDeletionWorker)(nil)

var _ libraryDeletionDeliveryExecutor = (*service.LibraryDeletionService)(nil)
