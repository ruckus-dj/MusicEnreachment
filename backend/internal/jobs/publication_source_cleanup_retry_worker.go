package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

const PublicationSourceCleanupRetryJobKind = "retry_publication_sources_v1"

// PublicationSourceCleanupRetryArgs contains only the durable operation identity.
type PublicationSourceCleanupRetryArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (PublicationSourceCleanupRetryArgs) Kind() string { return PublicationSourceCleanupRetryJobKind }

// InsertOpts keeps this package's view of the shared retry kind on the same
// maintenance queue as the persistence admission arguments.
func (PublicationSourceCleanupRetryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: persistence.MaintenanceQueue}
}

type PublicationSourceCleanupRetryExecutor interface {
	ExecutePublicationSourceCleanupExplicitRetry(context.Context, uuid.UUID, int64, int) (service.PublicationSourceCleanupRunOutcome, error)
}

// PublicationSourceCleanupRetryWorker delegates all guarded work and settlement
// to the explicit retry service executor. Its recovery acknowledgement is valid
// only after that synchronous call returns.
type PublicationSourceCleanupRetryWorker struct {
	river.WorkerDefaults[PublicationSourceCleanupRetryArgs]
	executor PublicationSourceCleanupRetryExecutor
}

func NewPublicationSourceCleanupRetryWorker(executor PublicationSourceCleanupRetryExecutor) *PublicationSourceCleanupRetryWorker {
	return &PublicationSourceCleanupRetryWorker{executor: executor}
}

func (worker *PublicationSourceCleanupRetryWorker) Work(ctx context.Context, job *river.Job[PublicationSourceCleanupRetryArgs]) error {
	if worker == nil || worker.executor == nil || ctx == nil || job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("publication source cleanup retry worker or delivery identity is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.State == rivertype.JobStateRunning && (job.AttemptedAt == nil || job.AttemptedAt.IsZero()) {
		return errors.New("publication source cleanup retry River execution timestamp is missing")
	}
	if job.AttemptedAt != nil {
		ctx = deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
			JobID: job.ID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt,
		})
	}

	started := time.Now()
	outcome, executeErr := worker.executor.ExecutePublicationSourceCleanupExplicitRetry(ctx, job.Args.OperationID, job.ID, job.Attempt)
	logSourceCleanupOutcome(ctx, "source cleanup retry", job.Args.OperationID, job.ID, job.Attempt, started, outcome, executeErr)
	switch outcome {
	case service.PublicationSourceCleanupCompleted:
		if executeErr != nil {
			return filedecision.WithKind(
				maintenanceDeliveryError{"execute publication source cleanup retry delivery", executeErr},
				filedecision.CompletedCleanupOutstanding,
			)
		}
		return nil
	case service.PublicationSourceCleanupCancelled, service.PublicationSourceCleanupFailed, service.PublicationSourceCleanupRecoveryRequired:
		return nil
	case service.PublicationSourceCleanupBlocked:
		return publicationSourceCleanupRetryBlockedError(executeErr)
	default:
		return maintenanceDeliveryError{"publication source cleanup retry executor returned an unknown outcome", executeErr}
	}
}

func publicationSourceCleanupRetryBlockedError(err error) error {
	if err != nil {
		return maintenanceDeliveryError{"publication source cleanup retry delivery remains blocked", err}
	}
	return filedecision.WithKind(
		errors.New("publication source cleanup retry delivery remains blocked"),
		filedecision.Wait,
	)
}
