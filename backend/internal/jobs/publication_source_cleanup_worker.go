package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

const PublicationSourceCleanupJobKind = "cleanup_publication_sources_v1"

// PublicationSourceCleanupArgs contains only the durable operation identity.
type PublicationSourceCleanupArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (PublicationSourceCleanupArgs) Kind() string { return PublicationSourceCleanupJobKind }

// InsertOpts keeps this package's view of the shared cleanup kind on the same
// maintenance queue as the persistence admission arguments.
func (PublicationSourceCleanupArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: persistence.MaintenanceQueue}
}

type PublicationSourceCleanupExecutor interface {
	ExecutePublicationSourceCleanupDelivery(context.Context, uuid.UUID, int64, int) (service.PublicationSourceCleanupRunOutcome, error)
}

// PublicationSourceCleanupWorker delegates all guarded work and settlement to
// the service executor. Its recovery acknowledgement is valid only after that
// synchronous call returns.
type PublicationSourceCleanupWorker struct {
	river.WorkerDefaults[PublicationSourceCleanupArgs]
	executor PublicationSourceCleanupExecutor
}

func NewPublicationSourceCleanupWorker(executor PublicationSourceCleanupExecutor) *PublicationSourceCleanupWorker {
	return &PublicationSourceCleanupWorker{executor: executor}
}

func (worker *PublicationSourceCleanupWorker) Work(ctx context.Context, job *river.Job[PublicationSourceCleanupArgs]) error {
	if worker == nil || worker.executor == nil || ctx == nil || job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("publication source cleanup worker or delivery identity is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	started := time.Now()
	outcome, executeErr := worker.executor.ExecutePublicationSourceCleanupDelivery(ctx, job.Args.OperationID, job.ID, job.Attempt)
	logSourceCleanupOutcome(ctx, "source cleanup", job.Args.OperationID, job.ID, job.Attempt, started, outcome, executeErr)
	switch outcome {
	case service.PublicationSourceCleanupCompleted:
		if executeErr != nil {
			return filedecision.WithKind(
				maintenanceDeliveryError{"execute publication source cleanup delivery", executeErr},
				filedecision.CompletedCleanupOutstanding,
			)
		}
		return nil
	case service.PublicationSourceCleanupFailed, service.PublicationSourceCleanupRecoveryRequired:
		if deliverydiagnostic.FailureWasPersisted(ctx) {
			return nil
		}
		if executeErr == nil {
			// A fenced business failure can be reported without a Go error.
			// This fallback does not overwrite more specific facts from the runner.
			deliverydiagnostic.ReportFailure(ctx, deliverydiagnostic.Outcome{
				Reason: "reason_unknown", Stage: deliverydiagnostic.StageCleaningUp,
				Action: deliverydiagnostic.ActionCleanup, Role: deliverydiagnostic.RoleSourceFile,
			})
		} else {
			acknowledgeChildFailure(ctx, executeErr)
		}
		return nil
	case service.PublicationSourceCleanupCancelled:
		return nil
	case service.PublicationSourceCleanupBlocked:
		return cleanupWorkerBlockedError(executeErr)
	default:
		return maintenanceDeliveryError{"publication source cleanup executor returned an unknown outcome", executeErr}
	}
}

func logSourceCleanupOutcome(ctx context.Context, family string, operationID uuid.UUID, jobID int64, attempt int, started time.Time, outcome service.PublicationSourceCleanupRunOutcome, err error) {
	reason := "unknown_outcome"
	switch outcome {
	case service.PublicationSourceCleanupCompleted, service.PublicationSourceCleanupCancelled,
		service.PublicationSourceCleanupFailed, service.PublicationSourceCleanupRecoveryRequired, service.PublicationSourceCleanupBlocked:
		reason = string(outcome)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		reason = maintenanceReason(err)
	}
	logMaintenanceOutcome(ctx, family, operationID, jobID, attempt, "delivery", started, reason,
		err != nil || outcome != service.PublicationSourceCleanupCompleted)
}

func cleanupWorkerBlockedError(err error) error {
	if err != nil {
		return maintenanceDeliveryError{"publication source cleanup delivery remains blocked", err}
	}
	return filedecision.WithKind(
		errors.New("publication source cleanup delivery remains blocked"),
		filedecision.Wait,
	)
}
