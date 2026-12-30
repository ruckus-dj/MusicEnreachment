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
	failedOutcome := func(message string, err error, missingVersion bool) persistence.SourceAnalysisArtifactCleanupOutcome {
		facts := deliverydiagnostic.Facts{
			Stage: deliverydiagnostic.StageCleaningUp, Action: deliverydiagnostic.ActionCleanup, Role: deliverydiagnostic.RoleAnalysisArtifact,
		}
		switch {
		case errors.Is(err, sourcefs.ErrRegisteredArtifactChanged) && missingVersion:
			facts.Reason = deliverydiagnostic.ReasonFileVersionUnavailable
		case errors.Is(err, sourcefs.ErrRegisteredArtifactChanged):
			deliverydiagnostic.ReportInputDifference(ctx, "artifact_version", true, true, true)
			facts.Reason = "inputs_changed"
			facts.NextStep = deliverydiagnostic.NextCheckInputs
		}
		if err != nil {
			facts = describeDeliveryCause(deliverydiagnostic.WithFacts(err, facts))
		}
		return persistence.SourceAnalysisArtifactCleanupOutcome{SafeError: message, Diagnostic: facts}
	}
	err = worker.repository.RunSourceAnalysisArtifactCleanupDelivery(ctx, fence, func(ctx context.Context, artifact persistence.SourceAnalysisArtifact) (persistence.SourceAnalysisArtifactCleanupOutcome, error) {
		started := time.Now()
		if artifact.CleanupWorkDirectory == "" {
			logMaintenanceOutcome(ctx, "staged artifact cleanup", operation.ID, job.ID, job.Attempt, "unlink", started, "work_directory_missing", true)
			return failedOutcome("The registered work directory is unavailable.", nil, false), nil
		}
		version := artifact.StagedVersion()
		outcome, err := worker.cleaner.RemoveRegisteredVersion(ctx, artifact.CleanupWorkDirectory, artifact.RelativeOutputPath, version)
		missingVersion := errors.Is(err, sourcefs.ErrRegisteredArtifactChanged) && !version.Valid()
		reason := maintenanceReason(err)
		if outcome == sourcefs.CleanupMissing {
			reason = "already_missing"
		} else if missingVersion {
			reason = deliverydiagnostic.ReasonFileVersionUnavailable
		}
		logMaintenanceOutcome(ctx, "staged artifact cleanup", operation.ID, job.ID, job.Attempt, "unlink", started, reason, err != nil)
		if err != nil {
			if errors.Is(err, sourcefs.ErrRegisteredArtifactChanged) {
				if missingVersion {
					return failedOutcome("No version was recorded for the staged file. No file was removed.", err, true), nil
				}
				return failedOutcome("The staged file does not match its recorded version. No file was removed.", err, false), nil
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return failedOutcome("Staged artifact cleanup timed out.", err, false), nil
			}
			if errors.Is(err, context.Canceled) {
				return failedOutcome("Staged artifact cleanup was cancelled.", err, false), nil
			}
			return failedOutcome("The staged analysis artifact could not be cleaned up.", err, false), nil
		}
		return persistence.SourceAnalysisArtifactCleanupOutcome{Succeeded: true}, nil
	})
	if err == nil {
		worker.operations.Notify(operation.ID)
	}
	return err
}

var errCleanupDeliveryFence = errors.New("source analysis artifact cleanup delivery fence is stale")

var _ river.Worker[service.SourceAnalysisArtifactCleanupJobArgs] = (*SourceAnalysisArtifactCleanupWorker)(nil)
