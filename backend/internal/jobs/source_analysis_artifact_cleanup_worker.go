package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type sourceAnalysisArtifactCleanupRepository interface {
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	RunSourceAnalysisArtifactCleanupDelivery(context.Context, persistence.SourceAnalysisArtifactCleanupFence, persistence.SourceAnalysisArtifactCleanupExecutor) error
}

type SourceAnalysisArtifactCleanupWorker struct {
	river.WorkerDefaults[service.SourceAnalysisArtifactCleanupJobArgs]
	repository sourceAnalysisArtifactCleanupRepository
	operations *service.Operations
	cleaner    sourcefs.Cleaner
}

func NewSourceAnalysisArtifactCleanupWorker(repository sourceAnalysisArtifactCleanupRepository, operations *service.Operations) *SourceAnalysisArtifactCleanupWorker {
	return &SourceAnalysisArtifactCleanupWorker{repository: repository, operations: operations, cleaner: sourcefs.NewCleaner()}
}

func (worker *SourceAnalysisArtifactCleanupWorker) Work(ctx context.Context, job *river.Job[service.SourceAnalysisArtifactCleanupJobArgs]) (result error) {
	if job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 {
		return errCleanupDeliveryFence
	}
	deliveryStarted := time.Now()
	defer func() {
		logMaintenanceStage(ctx, "staged artifact cleanup", job.Args.OperationID, job.ID, job.Attempt, "delivery", deliveryStarted, result)
		if result != nil {
			result = maintenanceDeliveryError{"staged artifact cleanup delivery did not finish", result}
		}
	}()
	operation, err := worker.repository.GetOperation(ctx, job.Args.OperationID)
	if err != nil {
		return err
	}
	if operation.Kind != persistence.SourceAnalysisArtifactCleanupOperationKind || operation.RiverJobID == nil || *operation.RiverJobID != job.ID {
		return errCleanupDeliveryFence
	}
	fence := persistence.SourceAnalysisArtifactCleanupFence{OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: job.ID}
	if err := worker.operations.RunningForDelivery(ctx, operation, "cleaning_artifacts"); err != nil {
		return err
	}
	var firstCleanupFailure error
	recordCleanupFailure := func(err error) {
		if firstCleanupFailure != nil {
			return
		}
		facts := deliverydiagnostic.Facts{
			Stage: deliverydiagnostic.StageCleaningUp, Action: deliverydiagnostic.ActionCleanup, Role: deliverydiagnostic.RoleAnalysisArtifact,
		}
		switch {
		case errors.Is(err, sourcefs.ErrRegisteredArtifactChanged):
			facts.Reason = "inputs_changed"
			facts.NextStep = deliverydiagnostic.NextCheckInputs
		case errors.Is(err, sourcefs.ErrStagedWitnessUnavailable):
			facts.Reason = deliverydiagnostic.ReasonFileWitnessUnavailable
		}
		firstCleanupFailure = deliverydiagnostic.WithFacts(err, facts)
	}
	err = worker.repository.RunSourceAnalysisArtifactCleanupDelivery(ctx, fence, func(ctx context.Context, artifact persistence.SourceAnalysisArtifact) (persistence.SourceAnalysisArtifactCleanupOutcome, error) {
		started := time.Now()
		if artifact.CleanupWorkDirectory == "" {
			logMaintenanceOutcome(ctx, "staged artifact cleanup", operation.ID, job.ID, job.Attempt, "unlink", started, "work_directory_missing", true)
			recordCleanupFailure(errors.New("registered work directory is unavailable"))
			return persistence.SourceAnalysisArtifactCleanupOutcome{SafeError: "The registered work directory is unavailable."}, nil
		}
		outcome, err := worker.cleaner.RemoveRegisteredWitness(ctx, artifact.CleanupWorkDirectory, artifact.RelativeOutputPath, artifact.FileWitness)
		reason := maintenanceReason(err)
		if outcome == sourcefs.CleanupMissing {
			reason = "already_missing"
		}
		logMaintenanceOutcome(ctx, "staged artifact cleanup", operation.ID, job.ID, job.Attempt, "unlink", started, reason, err != nil)
		if err != nil {
			recordCleanupFailure(err)
			if errors.Is(err, sourcefs.ErrRegisteredArtifactChanged) || errors.Is(err, sourcefs.ErrStagedWitnessUnavailable) {
				return persistence.SourceAnalysisArtifactCleanupOutcome{SafeError: "The staged file no longer has a verifiable identity. No file was removed."}, nil
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return persistence.SourceAnalysisArtifactCleanupOutcome{SafeError: "Staged artifact cleanup timed out."}, nil
			}
			if errors.Is(err, context.Canceled) {
				return persistence.SourceAnalysisArtifactCleanupOutcome{SafeError: "Staged artifact cleanup was cancelled."}, nil
			}
			return persistence.SourceAnalysisArtifactCleanupOutcome{SafeError: "The staged analysis artifact could not be cleaned up."}, nil
		}
		return persistence.SourceAnalysisArtifactCleanupOutcome{Succeeded: true}, nil
	})
	if err == nil {
		acknowledgeChildFailure(ctx, firstCleanupFailure)
		worker.operations.Notify(operation.ID)
	}
	return err
}

var errCleanupDeliveryFence = errors.New("source analysis artifact cleanup delivery fence is stale")

var _ river.Worker[service.SourceAnalysisArtifactCleanupJobArgs] = (*SourceAnalysisArtifactCleanupWorker)(nil)
