package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type matchingWorkerRepository interface {
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	ClaimMatchingDelivery(context.Context, uuid.UUID, int, int64, int) (persistence.MatchingDeliveryClaim, persistence.MatchingDeliveryClaimOutcome, error)
	ConsumePendingMatchingDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error)
	FailMatchingDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, string, deliverydiagnostic.Facts) (bool, error)
	PublishMatchingEvaluationForDelivery(context.Context, uuid.UUID, int, int64, int64, persistence.IncomingMatchEvaluation, map[uuid.UUID]*string) (bool, error)
}

type MatchingEvaluationWorker struct {
	river.WorkerDefaults[service.MatchingEvaluationOperationArgs]
	repository  matchingWorkerRepository
	evaluator   *service.MatchingEvaluationService
	operations  *service.Operations
	acquisition *service.MatchingAcquisitionService
}

func NewMatchingEvaluationWorker(repository matchingWorkerRepository, evaluator *service.MatchingEvaluationService, operations *service.Operations) *MatchingEvaluationWorker {
	return &MatchingEvaluationWorker{repository: repository, evaluator: evaluator, operations: operations}
}

func (worker *MatchingEvaluationWorker) WithAcquisition(acquisition *service.MatchingAcquisitionService) *MatchingEvaluationWorker {
	worker.acquisition = acquisition
	return worker
}

func (*MatchingEvaluationWorker) Timeout(job *river.Job[service.MatchingEvaluationOperationArgs]) time.Duration {
	if job != nil && (job.Args.RecoveryVersion != 0 || job.JobRow != nil && job.Queue == persistence.MusicBrainzFetchQueue) {
		return 30 * time.Minute
	}
	// A local wake crossing the acquisition cutoff can need a third graph
	// read. The tag selects only the budget. Work still claims the live route.
	if job != nil && job.JobRow != nil && job.Queue == persistence.MatchingLocalQueue &&
		slices.Contains(job.Tags, persistence.MatchingAcquisitionCurrentFallbackWait) {
		return 3 * time.Minute
	}
	return 0
}

func (worker *MatchingEvaluationWorker) Work(ctx context.Context, job *river.Job[service.MatchingEvaluationOperationArgs]) error {
	if worker == nil || worker.repository == nil || worker.evaluator == nil || worker.operations == nil || job == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return fmt.Errorf("matching evaluation worker is not configured")
	}
	operation, err := worker.repository.GetOperation(ctx, job.Args.OperationID)
	if err != nil {
		return err
	}
	if operation.Kind != (service.MatchingEvaluationOperationArgs{}).Kind() {
		return fmt.Errorf("operation is not a matching evaluation")
	}
	if operation.State == "succeeded" || operation.State == "failed" {
		return nil
	}
	if worker.acquisition != nil {
		handled, changed, err := worker.acquisition.ContinueCurrentFallbackWake(ctx, operation.ID, job.ID, job.Attempt)
		if handled && job.Queue == persistence.MusicBrainzFetchQueue && errors.Is(err, persistence.ErrCatalogDisabled) {
			return snoozeDelivery(time.Second, err)
		}
		if changed {
			worker.operations.Notify(operation.ID)
		}
		if handled || err != nil {
			return err
		}
		handled, changed, err = worker.acquisition.ContinueCurrentArtistCalculationWake(ctx, operation.ID, job.ID, job.Attempt)
		if changed {
			worker.operations.Notify(operation.ID)
		}
		if handled && errors.Is(err, persistence.ErrCurrentArtistWakeInputsChanged) {
			return snoozeDelivery(time.Second, err)
		}
		if handled || err != nil {
			return err
		}
	}
	claim, outcome, err := worker.repository.ClaimMatchingDelivery(ctx, operation.ID, operation.Attempt, job.ID, job.Attempt)
	if err != nil {
		return err
	}
	switch outcome {
	case persistence.MatchingDeliveryNotClaimed:
		return nil
	case persistence.MatchingDeliveryObsolete:
		worker.operations.Notify(operation.ID)
		return nil
	case persistence.MatchingDeliveryBusy:
		return snoozeDelivery(time.Second, errDeliveryResourceBusy)
	case persistence.MatchingDeliveryGroupingDirty:
		return snoozeDelivery(time.Second, service.ErrMatchingGroupingDirty)
	case persistence.MatchingDeliveryClaimed:
	default:
		return fmt.Errorf("matching delivery claim outcome is invalid")
	}
	if operation.Stage == persistence.MatchingRecordingRetryStage {
		repository, ok := worker.repository.(interface {
			RestartRequiredRecordingMatchingDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error)
		})
		if !ok {
			return fmt.Errorf("required recording retry repository is unavailable")
		}
		changed, err := repository.RestartRequiredRecordingMatchingDelivery(ctx, operation.ID, operation.Attempt, job.ID, claim)
		if changed {
			worker.operations.Notify(operation.ID)
		}
		return err
	}
	// Manual plans have their own immutable schema, not automatic acquisition intents.
	var mode struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal(operation.InputSnapshot, &mode) == nil && mode.Mode == "manual_review" {
		return worker.workManualReleaseLookup(ctx, operation, claim, job.ID)
	}
	if reader, ok := worker.repository.(interface {
		GetMatchingAcquisition(context.Context, uuid.UUID) (persistence.MatchingAcquisitionSnapshot, bool, error)
	}); ok {
		snapshot, exists, err := reader.GetMatchingAcquisition(ctx, operation.ID)
		if errors.Is(err, persistence.ErrMatchingDiscoveryProvenanceMissing) {
			changed, err := worker.repository.FailMatchingDelivery(ctx, operation.ID, operation.Attempt, job.ID, claim,
				"The saved matching evidence is unavailable. Matching must be planned again.",
				deliverydiagnostic.Facts{Reason: "invalid_input", RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs})
			if err != nil {
				return err
			}
			if changed {
				worker.operations.Notify(operation.ID)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if exists && worker.acquisition != nil {
			changed, handled, err := worker.acquisition.DispatchCurrentArtistHydration(ctx, snapshot, operation.ID, operation.Attempt, job.ID, claim)
			if changed {
				worker.operations.Notify(operation.ID)
			}
			if handled || err != nil {
				return err
			}
		}
	}
	var runFence persistence.MatchingRunFenceSnapshot
	var hasRunFence bool
	if reader, ok := worker.repository.(interface {
		GetMatchingRunFence(context.Context, uuid.UUID) (persistence.MatchingRunFenceSnapshot, bool, error)
	}); ok {
		var fenceErr error
		runFence, hasRunFence, fenceErr = reader.GetMatchingRunFence(ctx, operation.ID)
		if fenceErr != nil {
			return worker.failSavedPlan(ctx, operation, claim, job.ID, deliverydiagnostic.FactsOf(fenceErr))
		}
	}
	if hasRunFence && runFence.Version == 2 && worker.acquisition == nil {
		return worker.failSavedPlan(ctx, operation, claim, job.ID, deliverydiagnostic.Facts{})
	}
	if hasRunFence && runFence.Version == 2 {
		if consumed, err := worker.repository.ConsumePendingMatchingDelivery(ctx, operation.ID, operation.Attempt, job.ID, claim); err != nil {
			return err
		} else if consumed {
			worker.operations.Notify(operation.ID)
			return nil
		}
		version := job.Args.RecoveryVersion
		if version != 0 && job.Queue != persistence.MusicBrainzFetchQueue {
			return worker.failSavedPlan(ctx, operation, claim, job.ID, deliverydiagnostic.Facts{})
		}
		changed, acquired, err := worker.acquisition.AdvanceDelivery(ctx, operation.ID, operation.Attempt, job.ID, claim, version)
		if err != nil {
			if musicbrainz.DeliveryDeferred(ctx) || errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
				return musicbrainz.ErrDeliveryDeferred
			}
			if errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
				return err
			}
			var dependencyFailure service.MatchingAcquisitionDependencyFailure
			if errors.As(err, &dependencyFailure) {
				repository, ok := worker.repository.(interface {
					FailMatchingDeliveryForProviderDependency(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, uuid.UUID, bool) (bool, error)
				})
				if !ok {
					return fmt.Errorf("matching provider dependency failure repository is unavailable")
				}
				recordingFailure := errors.Is(err, service.ErrMatchingAcquisitionRecordingCardsUnavailable)
				changed, err := repository.FailMatchingDeliveryForProviderDependency(ctx, operation.ID, operation.Attempt, job.ID, claim,
					dependencyFailure.RequestID, recordingFailure)
				if changed {
					worker.operations.Notify(operation.ID)
				}
				return err
			}
			if errors.Is(err, service.ErrMatchingAcquisitionRecordingCardsUnavailable) {
				repository, ok := worker.repository.(interface {
					FailRequiredRecordingMatchingDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error)
				})
				if !ok {
					return fmt.Errorf("required recording failure repository is unavailable")
				}
				changed, err := repository.FailRequiredRecordingMatchingDelivery(ctx, operation.ID, operation.Attempt, job.ID, claim)
				if changed {
					worker.operations.Notify(operation.ID)
				}
				return err
			}
			var safeError string
			switch {
			case !claim.RecordingDeadline.IsZero() && errors.Is(err, persistence.ErrCatalogDisabled):
				return worker.snoozeClaimedDelivery(ctx, operation, claim, job.ID, err)
			case errors.Is(err, persistence.ErrMatchingAcquisitionValidationContention):
				return worker.snoozeClaimedDelivery(ctx, operation, claim, job.ID, deliverydiagnostic.WithFacts(err, deliverydiagnostic.Facts{
					Reason: "database_contention", Stage: deliverydiagnostic.StageMatching, Action: deliverydiagnostic.ActionReconcileMatching,
					RetryCondition: deliverydiagnostic.RetryResourceAvailable, NextStep: deliverydiagnostic.NextWait,
				}))
			case errors.Is(err, persistence.ErrMatchingArtistHeaderInputsChanged):
				return worker.snoozeClaimedDelivery(ctx, operation, claim, job.ID, err)
			case errors.Is(err, service.ErrMatchingAcquisitionReceiptMissing):
				err = deliverydiagnostic.WithFacts(err, deliverydiagnostic.Facts{
					Reason: "provider_result_missing", Role: deliverydiagnostic.RoleProviderResponse,
					RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs,
				})
				return worker.refreshStaleArtistDelivery(ctx, operation, claim, job.ID, runFence.GroupID, "advance_acquisition", err)
			case errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale),
				len(runFence.LayoutTarget) != 0 && errors.Is(err, persistence.ErrIncomingMatchConflict):
				facts := describeDeliveryCause(err)
				facts.RetryCondition, facts.NextStep = deliverydiagnostic.RetryInputsRefreshed, deliverydiagnostic.NextCheckInputs
				err = deliverydiagnostic.WithFacts(err, facts)
				return worker.refreshStaleArtistDelivery(ctx, operation, claim, job.ID, runFence.GroupID, "advance_acquisition", err)
			case musicbrainz.TerminalRequestFailure(err):
				safeError = "MusicBrainz could not supply the required matching data."
			case errors.Is(err, service.ErrInvalidMatchingAcquisitionResponse):
				slog.WarnContext(ctx, "accepted matching acquisition response is invalid", "operation_id", operation.ID,
					"job_id", job.ID, "attempt", job.Attempt, "stage", "matching", "reason", "invalid_response")
				safeError = "The accepted provider response is invalid for matching."
			default:
				return err
			}
			changed, err = worker.repository.FailMatchingDelivery(ctx, operation.ID, operation.Attempt, job.ID, claim, safeError,
				deliverydiagnostic.Facts{Reason: "invalid_response", Role: deliverydiagnostic.RoleProviderResponse})
			if err != nil {
				return err
			}
			if changed {
				worker.operations.Notify(operation.ID)
			}
			return nil
		}
		if changed {
			worker.operations.Notify(operation.ID)
		}
		if !acquired {
			return worker.failInvalidPlan(ctx, operation, claim, job.ID)
		}
		return nil
	}

	return worker.failInvalidPlan(ctx, operation, claim, job.ID)
}

func (worker *MatchingEvaluationWorker) refreshStaleArtistDelivery(ctx context.Context, operation *persistence.Operation, claim persistence.MatchingDeliveryClaim, jobID int64, groupID uuid.UUID, phase string, cause error) error {
	repository, ok := worker.repository.(interface {
		RefreshStaleArtistMatchingDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, persistence.StaleArtistMatchingFailure) (bool, error)
	})
	if !ok {
		return fmt.Errorf("artist matching refresh repository is unavailable")
	}
	changed, err := repository.RefreshStaleArtistMatchingDelivery(ctx, operation.ID, operation.Attempt, jobID, claim,
		persistence.StaleArtistMatchingFailure{SafeMessage: "The accepted matching evidence changed. Matching will be evaluated again.", Cause: cause})
	if err == nil && changed {
		persistence.LogMatchingRejection(ctx, phase, cause,
			slog.String("run_id", operation.ID.String()), slog.String("group_id", groupID.String()),
			slog.Int64("job_id", jobID), slog.Int("attempt", operation.Attempt), slog.Int64("execution_epoch", claim.ExecutionEpoch))
		worker.operations.Notify(operation.ID)
	}
	return err
}

func (worker *MatchingEvaluationWorker) workManualReleaseLookup(ctx context.Context, operation *persistence.Operation, claim persistence.MatchingDeliveryClaim, jobID int64) error {
	var input struct {
		SchemaVersion int             `json:"schema_version"`
		Mode          string          `json:"mode"`
		RequestID     uuid.UUID       `json:"request_id"`
		GroupID       uuid.UUID       `json:"group_id"`
		GroupRevision string          `json:"group_revision"`
		Evaluation    *string         `json:"evaluation_revision"`
		ReleaseMBID   uuid.UUID       `json:"selected_release_mbid"`
		Plan          json.RawMessage `json:"plan"`
		GroupContext  json.RawMessage `json:"group_context"`
		SourceContext json.RawMessage `json:"source_context"`
		LookupID      uuid.UUID       `json:"lookup_operation_id"`
	}
	fail := func(facts deliverydiagnostic.Facts) error {
		changed, err := worker.repository.FailMatchingDelivery(ctx, operation.ID, operation.Attempt, jobID, claim,
			"The saved manual matching lookup is invalid or no longer current.", facts)
		if err != nil {
			return err
		}
		if changed {
			worker.operations.Notify(operation.ID)
		}
		return nil
	}
	if decodeMatchingJSON(operation.InputSnapshot, &input) != nil || input.SchemaVersion != 1 || input.Mode != "manual_review" ||
		input.RequestID == uuid.Nil || input.GroupID == uuid.Nil || input.GroupRevision == "" || input.Evaluation != nil && *input.Evaluation == "" ||
		input.ReleaseMBID == uuid.Nil || input.LookupID == uuid.Nil || !json.Valid(input.Plan) || !json.Valid(input.GroupContext) || !json.Valid(input.SourceContext) {
		return fail(deliverydiagnostic.Facts{Reason: "invalid_input", NextStep: deliverydiagnostic.NextCheckInputs})
	}
	getter, ok := worker.repository.(interface {
		GetManualReleaseMatchingRun(context.Context, uuid.UUID) (persistence.ManualMatchingRunSnapshot, bool, error)
	})
	if !ok {
		return fail(deliverydiagnostic.Facts{})
	}
	snapshot, exists, err := getter.GetManualReleaseMatchingRun(ctx, input.RequestID)
	if err != nil {
		return err
	}
	if !exists || snapshot.RunID != operation.ID || snapshot.GroupID != input.GroupID || snapshot.LookupOperationID != input.LookupID || snapshot.SelectedReleaseMBID != input.ReleaseMBID || snapshot.GroupRevision != input.GroupRevision || !manualRevisionMatches(snapshot.ExpectedEvaluationRevision, input.Evaluation) {
		cause := persistence.ErrIncomingMatchConflict
		if exists && snapshot.RunID == operation.ID && snapshot.GroupID == input.GroupID {
			cause = deliverydiagnostic.InputChange(ctx, cause, "group_revision", true, snapshot.GroupRevision != "", snapshot.GroupRevision != input.GroupRevision)
			cause = deliverydiagnostic.InputChange(ctx, cause, "evaluation_revision", input.Evaluation != nil, snapshot.ExpectedEvaluationRevision != nil,
				!manualRevisionMatches(snapshot.ExpectedEvaluationRevision, input.Evaluation))
		}
		return fail(deliverydiagnostic.Facts{Reason: describeDeliveryCause(cause).Reason, RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs})
	}
	if snapshot.Pending {
		consumed, err := worker.repository.ConsumePendingMatchingDelivery(ctx, operation.ID, operation.Attempt, jobID, claim)
		if err != nil {
			return err
		}
		if consumed {
			worker.operations.Notify(operation.ID)
		}
		return nil
	}
	prepared, err := worker.evaluator.PrepareManualReleaseLookup(ctx, snapshot)
	if err != nil {
		if errors.Is(err, service.ErrMatchingGroupingDirty) {
			return worker.snoozeClaimedDelivery(ctx, operation, claim, jobID, service.ErrMatchingGroupingDirty)
		}
		return fail(deliverydiagnostic.FactsOf(err))
	}
	changed, err := worker.evaluator.PublishForDelivery(ctx, worker.repository, prepared, operation.ID, operation.Attempt, jobID, claim.ExecutionEpoch)
	if err != nil {
		if errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) {
			facts := describeDeliveryCause(err)
			facts.RetryCondition, facts.NextStep = deliverydiagnostic.RetryInputsRefreshed, deliverydiagnostic.NextCheckInputs
			return fail(facts)
		}
		return err
	}
	if changed {
		worker.operations.Notify(operation.ID)
	}
	return nil
}

func (worker *MatchingEvaluationWorker) snoozeClaimedDelivery(ctx context.Context, operation *persistence.Operation, claim persistence.MatchingDeliveryClaim, jobID int64, cause error) error {
	releaser, ok := worker.repository.(interface {
		ReleaseMatchingDeliveryClaim(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error)
	})
	if !ok {
		return fmt.Errorf("matching delivery claim release is unavailable")
	}
	released, err := releaser.ReleaseMatchingDeliveryClaim(ctx, operation.ID, operation.Attempt, jobID, claim)
	if err != nil || !released {
		return err
	}
	return snoozeDelivery(time.Second, cause)
}

func manualRevisionMatches(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func (worker *MatchingEvaluationWorker) failInvalidPlan(ctx context.Context, operation *persistence.Operation, claim persistence.MatchingDeliveryClaim, jobID int64) error {
	return worker.failSavedPlan(ctx, operation, claim, jobID, deliverydiagnostic.Facts{Reason: "invalid_input", NextStep: deliverydiagnostic.NextCheckInputs})
}

func (worker *MatchingEvaluationWorker) failSavedPlan(ctx context.Context, operation *persistence.Operation, claim persistence.MatchingDeliveryClaim, jobID int64, facts deliverydiagnostic.Facts) error {
	changed, err := worker.repository.FailMatchingDelivery(ctx, operation.ID, operation.Attempt, jobID, claim,
		"The saved matching evaluation plan is invalid or unsupported.", facts)
	if err != nil {
		return err
	}
	if changed {
		worker.operations.Notify(operation.ID)
	}
	return nil
}

func decodeMatchingJSON(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("matching plan contains trailing data")
	}
	return nil
}

var _ river.Worker[service.MatchingEvaluationOperationArgs] = (*MatchingEvaluationWorker)(nil)
