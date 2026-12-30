package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

const (
	analysisSafeInvalidInput = "The source analysis input is invalid. Start a new analysis."
	analysisSafeNotReady     = "The source analysis requires a completed setup on a supported server platform."
	analysisSafeInterrupted  = "The source analysis was interrupted. Pending work will be resumed."

	// sourceAnalysisArtifactRetirementTimeout bounds best-effort release of a
	// used staged copy, including after the delivery context is canceled.
	sourceAnalysisArtifactRetirementTimeout = 5 * time.Second
)

type analysisWorkerRepository interface {
	variantAnalysisRepository
	service.SourceAnalysisRepository
	service.SourceAnalysisCacheLookup
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	StartNormalizedSourceAnalysisDelivery(context.Context, uuid.UUID, persistence.SourceAnalysisOperationDelivery, string, string) (*persistence.Operation, []persistence.SourceAnalysisToolSelection, string, error)
	ListNormalizedSourceAnalysisExecution(context.Context, uuid.UUID, int, int64) ([]persistence.SourceAnalysisExecution, error)
	GetNormalizedSourceAnalysisWork(context.Context, uuid.UUID) (*persistence.SourceAnalysisWork, *persistence.SourceLocation, error)
	ClaimSourceAnalysisStep(context.Context, persistence.SourceStepClaim) (int, error)
	ApplySourceSHA256(context.Context, persistence.SourceSHA256Apply) (*persistence.SourceMediaVariant, error)
	ApplySourceProbe(context.Context, persistence.SourceProbeApply) (*persistence.MediaProbeResult, error)
	ApplySourceFingerprint(context.Context, persistence.SourceFingerprintApply) (*persistence.SourceFingerprintResult, error)
	ApplySourceMetadata(context.Context, persistence.SourceMetadataApply) (*persistence.SourceMetadataResult, error)
	ReuseSourceProbe(context.Context, persistence.SourceStepClaim, int, uuid.UUID, string, int) (*persistence.MediaProbeResult, error)
	ReuseSourceFingerprint(context.Context, persistence.SourceStepClaim, int) (*persistence.SourceFingerprintResult, error)
	FailSourceAnalysisStep(context.Context, persistence.SourceStepFailure) error
	InvalidateSourceAnalysisWork(context.Context, persistence.SourceStepClaim, int) error
	SettleNormalizedSourceAnalysisDelivery(context.Context, uuid.UUID, persistence.SourceAnalysisOperationDelivery, string, string, string) error
	RecoverNormalizedSourceAnalysisDelivery(context.Context, uuid.UUID, persistence.SourceAnalysisOperationDelivery, string) error
	SourceAnalysisDeliveryStepsComplete(context.Context, uuid.UUID, persistence.SourceAnalysisOperationDelivery) (bool, error)
	CheckNormalizedSourceAnalysisToolHold(context.Context, uuid.UUID, uuid.UUID, int, int64, string) error
}

type analysisWorkerSettings interface {
	SetupCompleted(context.Context) (bool, error)
	GetToolsDirectory(context.Context) (string, bool, error)
}

// pendingDispatcher admits the next queued batch for a source root after a
// normalized analysis settles. The pending service owns the root-exclusive
// admission; the worker only wakes it after a committed terminal settlement, so
// the release of the operation's holds never strands pending siblings.
type pendingDispatcher interface {
	AdmitPending(context.Context, uuid.UUID) (*persistence.Operation, error)
}

// sourceAnalysisArtifactRetirer is an optional persistence capability. The
// worker asserts it at runtime so repositories used by fixtures and read-only
// callers do not have to implement staged-copy retirement. The repository owns
// the exact fence, resolves the managed work directory under its own lock, and
// invokes remove only for a copy this delivery may release.
type sourceAnalysisArtifactRetirer interface {
	RetireSourceAnalysisWorkArtifact(context.Context, uuid.UUID, persistence.SourceAnalysisOperationDelivery, uuid.UUID, func(workDirectory string, artifact persistence.SourceAnalysisArtifact) error) error
}

type SourceAnalysisWorker struct {
	river.WorkerDefaults[service.SourceAnalysisJobArgs]
	repository        analysisWorkerRepository
	operations        *service.Operations
	toolsDirectory    service.ToolsDirectoryReader
	runtimeSettings   analysisWorkerSettings
	platform          settings.PlatformState
	preparer          service.SourceAnalysisPreparing
	inputPreparer     service.SourceAnalysisInputPreparing
	pendingDispatcher pendingDispatcher
}

func NewSourceAnalysisWorker(repository analysisWorkerRepository, operations *service.Operations, toolsDirectory service.ToolsDirectoryReader, runtimeSettings analysisWorkerSettings, platform settings.PlatformState) *SourceAnalysisWorker {
	return &SourceAnalysisWorker{repository: repository, operations: operations, toolsDirectory: toolsDirectory,
		runtimeSettings: runtimeSettings, platform: platform}
}

// WithPreparer makes the step engine replaceable in deterministic worker tests.
func (worker *SourceAnalysisWorker) WithPreparer(preparer service.SourceAnalysisPreparing) *SourceAnalysisWorker {
	worker.preparer = preparer
	return worker
}

// WithInputPreparer wires the single per-work source input lifecycle.
func (worker *SourceAnalysisWorker) WithInputPreparer(preparer service.SourceAnalysisInputPreparing) *SourceAnalysisWorker {
	worker.inputPreparer = preparer
	return worker
}

// SetPendingDispatcher wires the root-scoped pending admission wake. It is set
// after composition because the pending service depends on the running River
// client.
func (worker *SourceAnalysisWorker) SetPendingDispatcher(dispatcher pendingDispatcher) {
	worker.pendingDispatcher = dispatcher
}

func (worker *SourceAnalysisWorker) Work(ctx context.Context, job *river.Job[service.SourceAnalysisJobArgs]) (result error) {
	if job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 {
		return persistence.ErrSourceAnalysisStale
	}
	stopRead := provideractivity.ObserveExecution(ctx, provideractivity.StageReadingState)
	defer func() { stopRead(result) }()
	started := time.Now()
	operation, err := worker.repository.GetOperation(ctx, job.Args.OperationID)
	if err != nil {
		logMaintenanceStage(ctx, "source analysis", job.Args.OperationID, job.ID, job.Attempt, "read_state", started, err)
		return err
	}
	if operation.Kind != service.SourceAnalysisOperationKind {
		return fmt.Errorf("operation %s is not a source analysis", operation.ID)
	}
	if operation.State == "succeeded" || operation.State == "failed" {
		return nil
	}
	snapshot, err := persistence.ValidateSourceAnalysisOperationContract(operation)
	if operation.RiverJobID == nil || *operation.RiverJobID != job.ID {
		return nil // Stale delivery: it owns no current execution fence.
	}
	if err != nil {
		return worker.terminalFailure(ctx, operation, job.ID, service.SourceAnalysisStageQueued, analysisSafeInvalidInput, invalidAnalysisDiagnostic())
	}
	delivery := persistence.SourceAnalysisOperationDelivery{Attempt: operation.Attempt, JobID: job.ID}
	if operation.State == "running" {
		complete, err := worker.repository.SourceAnalysisDeliveryStepsComplete(ctx, operation.ID, delivery)
		if err != nil {
			if errors.Is(err, persistence.ErrSourceAnalysisStale) {
				return nil
			}
			return err
		}
		if complete {
			return worker.settleDelivery(ctx, operation, job.ID, "succeeded", service.SourceAnalysisStageApplying, "", deliverydiagnostic.Facts{})
		}
		rootID := operation.TargetSourceRootID
		if err := worker.repository.RecoverNormalizedSourceAnalysisDelivery(ctx, operation.ID, delivery, analysisSafeInterrupted); err != nil {
			if errors.Is(err, persistence.ErrSourceAnalysisStale) {
				return nil
			}
			return err
		}
		operation, err = worker.repository.GetOperation(ctx, operation.ID)
		if err != nil {
			return err
		}
		if operation.State != "failed" || (operation.Stage != "recovered" && operation.Stage != "source_changed") {
			return nil
		}
		operation.TargetSourceRootID = rootID
		worker.finishNormalizedDelivery(ctx, operation)
		return nil
	}
	if operation.State != "queued" {
		return worker.terminalFailure(ctx, operation, job.ID, service.SourceAnalysisStageQueued, analysisSafeInvalidInput, invalidAnalysisDiagnostic())
	}
	invalidatedQueuedWork := false
	for _, workID := range snapshot.WorkIDs {
		work, _, readErr := worker.repository.GetNormalizedSourceAnalysisWork(ctx, workID)
		if readErr != nil {
			return readErr
		}
		if work != nil && work.InvalidatedAt != nil {
			invalidatedQueuedWork = true
			break
		}
	}
	if !invalidatedQueuedWork {
		if err := worker.ready(ctx); err != nil {
			logMaintenanceOutcome(ctx, "source analysis", operation.ID, job.ID, job.Attempt, "read_state", started, "analysis_unavailable", true)
			return worker.terminalFailure(ctx, operation, job.ID, service.SourceAnalysisStageQueued, analysisSafeNotReady, describeDeliveryCause(err))
		}
	}
	admittedOperation := operation
	operation, selections, _, err := worker.repository.StartNormalizedSourceAnalysisDelivery(ctx, operation.ID, delivery, worker.platform.Platform.GOOS, worker.platform.Platform.GOARCH)
	if err != nil {
		logMaintenanceStage(ctx, "source analysis", admittedOperation.ID, job.ID, job.Attempt, "read_state", started, err)
		if errors.Is(err, persistence.ErrToolsRootMoveActive) {
			return snoozeDelivery(time.Second, err)
		}
		if errors.Is(err, persistence.ErrSourceAnalysisStale) {
			// A delivery that still owns the operation fence can become stale
			// before it acquires its work/root holds (for example, the root was
			// disabled after admission). Recover that exact delivery instead of
			// leaving it queued forever. Recovery intentionally does not wake
			// pending admission: the same unchanged work would immediately loop.
			return worker.recoverStaleDelivery(ctx, admittedOperation, delivery, describeDeliveryCause(err))
		}
		return err
	}
	snapshot.Tools = selections
	snapshot.ToolsReadRequired = len(selections) != 0
	cacheOnly := false
	snapshot.CacheOnlyReuse = &cacheOnly
	// A batch only owns the queued execution triples written at admission. It never
	// expands to newly-pending steps and never revisits source scans.
	executions, err := worker.repository.ListNormalizedSourceAnalysisExecution(ctx, operation.ID, operation.Attempt, job.ID)
	stopRead(err)
	logMaintenanceStage(ctx, "source analysis", operation.ID, job.ID, job.Attempt, "read_state", started, err)
	if err != nil {
		if errors.Is(err, persistence.ErrSourceAnalysisStale) {
			return worker.recoverStaleDelivery(ctx, operation, delivery, describeDeliveryCause(err))
		}
		return err
	}
	executions, err = sourceAnalysisExecutionGroup(executions)
	if err != nil {
		return worker.terminalFailure(ctx, operation, job.ID, service.SourceAnalysisStageQueued, analysisSafeInvalidInput, invalidAnalysisDiagnostic())
	}
	stopAnalysis := provideractivity.ObserveExecution(ctx, provideractivity.StageAnalyzingSource)
	groupErr := worker.runWorkGroup(ctx, operation, snapshot, job.ID, executions)
	stopAnalysis(groupErr)
	var singleFailure *sourceAnalysisStepFailure
	if groupErr != nil {
		if errors.Is(groupErr, service.ErrSourceAnalysisInputChanged) {
			return worker.terminalFailure(ctx, operation, job.ID, service.SourceAnalysisStageApplying,
				"The source file changed. Start a new analysis.", analysisInputDiagnostic(groupErr, deliverydiagnostic.StageAnalyzingSource))
		}
		if errors.Is(groupErr, context.Canceled) || errors.Is(groupErr, context.DeadlineExceeded) {
			return groupErr
		}
		if errors.Is(groupErr, persistence.ErrSourceAnalysisStale) {
			facts := describeDeliveryCause(groupErr)
			facts.FillMissing(deliverydiagnostic.Facts{Stage: deliverydiagnostic.StageAnalyzingSource})
			return worker.recoverStaleDelivery(ctx, operation, delivery, facts)
		}
		if !errors.As(groupErr, &singleFailure) {
			return groupErr
		}
	}
	worker.operations.Notify(operation.ID)
	if singleFailure != nil {
		return worker.terminalFailure(ctx, operation, job.ID, service.SourceAnalysisStageApplying, singleFailure.safeError, singleFailure.facts)
	}
	return worker.settleDelivery(ctx, operation, job.ID, "succeeded", service.SourceAnalysisStageApplying, "", deliverydiagnostic.Facts{})
}

func (worker *SourceAnalysisWorker) recoverStaleDelivery(ctx context.Context, operation *persistence.Operation, delivery persistence.SourceAnalysisOperationDelivery, facts deliverydiagnostic.Facts) error {
	rootID := operation.TargetSourceRootID
	facts.FillMissing(deliverydiagnostic.Facts{
		Stage: deliverydiagnostic.StageReadingState,
		Role:  deliverydiagnostic.RoleSource,
	})
	delivery.Failure = facts
	if err := worker.repository.RecoverNormalizedSourceAnalysisDelivery(ctx, operation.ID, delivery, analysisSafeInterrupted); err != nil {
		if errors.Is(err, persistence.ErrSourceAnalysisStale) {
			return nil
		}
		return err
	}
	recovered, err := worker.repository.GetOperation(ctx, operation.ID)
	if err != nil {
		return err
	}
	if recovered.State != "failed" || (recovered.Stage != "recovered" && recovered.Stage != "source_changed") {
		return nil
	}
	if rootID != nil {
		recovered.TargetSourceRootID = rootID
	}
	if recovered.Stage == "source_changed" {
		worker.finishNormalizedDelivery(ctx, recovered)
		return nil
	}
	worker.operations.Notify(operation.ID)
	return nil
}

func (worker *SourceAnalysisWorker) runWorkGroup(ctx context.Context, operation *persistence.Operation, snapshot persistence.SourceAnalysisOperationSnapshot, jobID int64, executions []persistence.SourceAnalysisExecution) error {
	if len(executions) == 0 {
		return nil
	}
	workID := executions[0].Work.ID
	claims := make(map[persistence.SourceStepName]int, len(executions))
	byStep := make(map[persistence.SourceStepName]persistence.SourceAnalysisExecution, len(executions))
	for _, execution := range executions {
		byStep[persistence.SourceStepName(execution.Step.Step)] = execution
	}
	ordered := make([]persistence.SourceStepName, 0, len(executions))
	for _, step := range []persistence.SourceStepName{persistence.SourceStepSHA256, persistence.SourceStepProbe, persistence.SourceStepFingerprint, persistence.SourceStepMetadata} {
		if _, ok := byStep[step]; ok {
			attempt, err := worker.repository.ClaimSourceAnalysisStep(ctx, persistence.SourceStepClaim{WorkID: workID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, Step: step})
			if err != nil {
				return err
			}
			claims[step] = attempt
			ordered = append(ordered, step)
		}
	}
	fence := persistence.SourceAnalysisArtifactFence{WorkID: workID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID}
	registry, ok := any(worker.repository).(interface {
		GetSourceAnalysisWorkExecution(context.Context, persistence.SourceAnalysisArtifactFence) (*persistence.SourceAnalysisWorkExecution, error)
	})
	if !ok {
		return fmt.Errorf("source analysis execution mode is unavailable")
	}
	execution, err := registry.GetSourceAnalysisWorkExecution(ctx, fence)
	if err != nil {
		return err
	}
	if execution == nil || execution.WorkID != workID || execution.ProcessingMode == "" {
		return fmt.Errorf("source analysis execution mode is unavailable")
	}
	if executions[0].Work.InvalidatedAt != nil {
		return service.ErrSourceAnalysisInputChanged
	}
	if worker.inputPreparer == nil {
		return fmt.Errorf("source analysis input preparer is unavailable")
	}
	steps := withoutAnalysisSteps(ordered, []persistence.SourceStepName{persistence.SourceStepSHA256})

	waiting := false
	acquire := func() error {
		if len(steps) == 0 {
			return nil
		}
		claim := variantClaim(fence, steps[0])
		ok, err := worker.repository.AcquireVariantAnalysis(ctx, claim, claims[claim.Step])
		if err != nil {
			return err
		}
		if !ok {
			waiting = true
			return river.JobSnooze(time.Second)
		}
		return nil
	}
	digest := executions[0].ExistingSHA256
	if _, hashing := byStep[persistence.SourceStepSHA256]; !hashing && digest != nil {
		if err := acquire(); err != nil {
			return err
		}
	}
	prepareStarted := time.Now()
	input, err := worker.inputPreparer.PrepareMode(ctx, fence, execution.ProcessingMode)
	logSourceAnalysisStep(ctx, fence, "", 0, "prepare_input", prepareStarted, maintenanceReason(err), err != nil)
	if err != nil {
		if errors.Is(err, service.ErrSourceAnalysisInputChanged) || digest != nil && errors.Is(err, service.ErrSourceAnalysisInputMissing) {
			err := worker.invalidateChangedInput(ctx, operation, jobID, executions, claims, err)
			return deliverydiagnostic.WithFacts(err, deliverydiagnostic.Facts{
				Action: deliverydiagnostic.ActionPrepareFile,
				Stage:  deliverydiagnostic.StagePreparingFile,
			})
		}
		// A superseded work identity is a delivery fence failure, not a step
		// outcome. Let the worker recover this delivery instead of writing a
		// failure into a work version that is no longer current.
		if errors.Is(err, persistence.ErrSourceAnalysisStale) {
			return err
		}
		facts := analysisInputDiagnostic(err, deliverydiagnostic.StagePreparingFile)
		return worker.failClaimedSteps(ctx, operation, jobID, executions, claims,
			safeAnalysisReadFailure(err, "The source file could not be prepared for analysis."), facts)
	}
	defer func() {
		// Every step reader has been joined by the loop below. Close the shared
		// input before its staged copy is retired, and keep both inside this
		// group's limiter permit so no sibling release races the removal.
		if closeErr := input.Close(); closeErr != nil {
			slog.WarnContext(ctx, "close prepared source analysis input", "work_id", workID, "operation_id", operation.ID, "reason", classifyBackgroundError(closeErr))
			return
		}
		if !waiting && input.ArtifactID != nil {
			worker.retireStagedArtifact(ctx, fence, *input.ArtifactID, input.ArtifactVersion)
		}
	}()
	if sha, selected := byStep[persistence.SourceStepSHA256]; selected {
		preparer := worker.preparer
		if preparer == nil {
			preparer = service.NewSourceAnalysisPreparer(service.SourceAnalysisPreparerConfig{})
		}
		attempt := claims[persistence.SourceStepSHA256]
		started := time.Now()
		prepared := preparer.Prepare(ctx, service.SourceAnalysisPrepareRequest{File: input.File, Targets: service.SourceAnalysisTargetSHA256})
		logSourceAnalysisComputation(ctx, fence, persistence.SourceStepSHA256, attempt, started, prepared.SHA256.State)
		if err := input.Validate(ctx); err != nil {
			if errors.Is(err, service.ErrSourceAnalysisInputChanged) {
				return worker.invalidateChangedInput(ctx, operation, jobID, executions, claims, err)
			}
			return worker.failClaimedSteps(ctx, operation, jobID, executions, claims,
				safeAnalysisReadFailure(err, "The source file could not be checked before saving the digest."), analysisInputDiagnostic(err, deliverydiagnostic.StageAnalyzingSource))
		}
		digest, err = worker.applyPreparedStep(ctx, operation, snapshot, jobID, sha, attempt, &sha.Work, persistence.SourceStepSHA256, prepared)
		if err != nil {
			var failure *sourceAnalysisStepFailure
			if !errors.As(err, &failure) {
				return err
			}
			// SHA already has a durable failure. Keep its diagnostic first.
			delete(claims, persistence.SourceStepSHA256)
			return errors.Join(err, worker.failClaimedSteps(ctx, operation, jobID, executions, claims,
				"Analysis requires a source digest.", failure.facts))
		}
		delete(claims, persistence.SourceStepSHA256)
		if err := acquire(); err != nil {
			return err
		}
	}
	if digest == nil {
		return worker.failClaimedSteps(ctx, operation, jobID, executions, claims,
			"Analysis requires a source digest.", invalidAnalysisDiagnostic())
	}
	if _, hashed := byStep[persistence.SourceStepSHA256]; hashed && len(steps) > 0 {
		if err := input.Validate(ctx); err != nil {
			if errors.Is(err, service.ErrSourceAnalysisInputChanged) || errors.Is(err, service.ErrSourceAnalysisInputMissing) {
				return worker.invalidateChangedInput(ctx, operation, jobID, executions, claims, err)
			}
			return worker.failClaimedSteps(ctx, operation, jobID, executions, claims, safeAnalysisReadFailure(err, "The source file could not be checked before analysis."), analysisInputDiagnostic(err, deliverydiagnostic.StageAnalyzingSource))
		}
	}
	missing := make([]persistence.SourceStepName, 0, len(steps))
	for _, step := range steps {
		hit, err := reuseVariantStep(ctx, worker.repository, variantClaim(fence, step), claims[step], *digest, snapshot, operation.RerunTarget)
		if err != nil {
			return err
		}
		if !hit {
			missing = append(missing, step)
		}
	}
	steps = missing
	var failures []error
	var toolConfig service.SourceAnalysisPreparerConfig
	toolConfigErr := error(nil)
	toolSteps := make([]persistence.SourceStepName, 0, len(steps))
	for _, step := range steps {
		if step == persistence.SourceStepProbe || step == persistence.SourceStepFingerprint {
			toolSteps = append(toolSteps, step)
		}
	}
	if len(toolSteps) != 0 {
		toolConfig, toolConfigErr = worker.preparerConfig(ctx, snapshot, &executions[0].Work, operation.ID, operation.Attempt, jobID, toolSteps...)
	}
	preparer := worker.preparer
	if preparer == nil {
		// All reusable results have already been selected.
		toolConfig.Cache = nil
		preparer = service.NewSourceAnalysisPreparer(toolConfig)
	}
	if toolConfigErr != nil {
		facts := describeDeliveryCause(toolConfigErr)
		facts.FillMissing(deliverydiagnostic.Facts{Role: deliverydiagnostic.RoleTool})
		for _, step := range toolSteps {
			failures = append(failures, worker.failStep(ctx, operation, byStep[step], step, claims[step], jobID,
				"The selected managed analysis tool is unavailable.", facts))
		}
		steps = withoutAnalysisSteps(steps, toolSteps)
	}
	type stepOutcome struct {
		step     persistence.SourceStepName
		prepared service.SourceAnalysisPreparation
		err      error
	}
	outcomes := make(chan stepOutcome, len(steps))
	runnerCtx, cancelRunners := context.WithCancel(ctx)
	defer cancelRunners()
	for _, step := range steps {
		step := step
		go func() {
			request := service.SourceAnalysisPrepareRequest{File: input.File, ServerPath: input.ServerPath, Targets: analysisTargets(step), ExistingSHA256: digest}
			if step == persistence.SourceStepFingerprint && snapshot.Mode == persistence.SourceAnalysisModeSingleStep && operation.RerunTarget && snapshot.TargetStep != nil && *snapshot.TargetStep == string(persistence.SourceStepFingerprint) {
				request.BypassFingerprintCache = true
			}
			// The metadata reader resolves the prepared pathname instead of the
			// pinned handle, so revalidate the shared input immediately before it
			// runs. A confirmed identity mismatch invalidates this work and stops
			// siblings; other validation failures remain step-local outcomes.
			if step == persistence.SourceStepMetadata {
				if err := input.Validate(runnerCtx); err != nil {
					outcomes <- stepOutcome{step: step, err: err}
					return
				}
			}
			started := time.Now()
			prepared := preparer.Prepare(runnerCtx, request)
			state := prepared.Probe.State
			switch step {
			case persistence.SourceStepFingerprint:
				state = prepared.Fingerprint.State
			case persistence.SourceStepMetadata:
				state = prepared.Metadata.State
			}
			logSourceAnalysisComputation(runnerCtx, fence, step, claims[step], started, state)
			outcomes <- stepOutcome{step: step, prepared: prepared}
		}()
	}
	inputChanged := false
	var invalidationErr error
	for range steps {
		outcome := <-outcomes // Join every runner before releasing the prepared input.
		if inputChanged {
			continue
		}
		if errors.Is(outcome.err, service.ErrSourceAnalysisInputChanged) || errors.Is(outcome.err, service.ErrSourceAnalysisInputMissing) {
			inputChanged = true
			cancelRunners()
			invalidationErr = worker.invalidateChangedInput(ctx, operation, jobID, executions, claims, outcome.err, outcome.step)
			continue
		}
		if outcome.err != nil {
			failures = append(failures, worker.failStep(ctx, operation, byStep[outcome.step], outcome.step, claims[outcome.step], jobID,
				safeAnalysisReadFailure(outcome.err, "The source file could not be checked before analysis."), analysisInputDiagnostic(outcome.err, deliverydiagnostic.StageAnalyzingSource)))
			continue
		}
		if err := input.Validate(ctx); err != nil {
			if errors.Is(err, service.ErrSourceAnalysisInputChanged) || errors.Is(err, service.ErrSourceAnalysisInputMissing) {
				inputChanged = true
				cancelRunners()
				invalidationErr = worker.invalidateChangedInput(ctx, operation, jobID, executions, claims, err, outcome.step)
				continue
			}
			failures = append(failures, worker.failStep(ctx, operation, byStep[outcome.step], outcome.step, claims[outcome.step], jobID,
				safeAnalysisReadFailure(err, "The source file could not be checked before saving the analysis."), analysisInputDiagnostic(err, deliverydiagnostic.StageAnalyzingSource)))
			continue
		}
		_, applyErr := worker.applyPreparedStep(ctx, operation, snapshot, jobID, byStep[outcome.step], claims[outcome.step], &executions[0].Work, outcome.step, outcome.prepared)
		if applyErr != nil {
			failures = append(failures, applyErr)
		}
	}
	if inputChanged {
		if invalidationErr != nil {
			return invalidationErr
		}
		return service.ErrSourceAnalysisInputChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(failures...)
}

// retireStagedArtifact releases the staged copy consumed by this exact delivery
// after all of its readers have finished. In-place work owns no copy and stays
// untouched. Removal is fenced by the repository and best-effort here: a failed
// or unavailable retirement is logged and never changes the analysis outcome.
func (worker *SourceAnalysisWorker) retireStagedArtifact(ctx context.Context, fence persistence.SourceAnalysisArtifactFence, artifactID uuid.UUID, version fileversion.Stamp) {
	retirer, ok := any(worker.repository).(sourceAnalysisArtifactRetirer)
	if !ok {
		return
	}
	cleaner := sourcefs.NewCleaner()
	// Cancellation of the delivery must not strand an owned copy, so detach the
	// context while still bounding the release.
	retireCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sourceAnalysisArtifactRetirementTimeout)
	defer cancel()
	err := retirer.RetireSourceAnalysisWorkArtifact(retireCtx, fence.WorkID,
		persistence.SourceAnalysisOperationDelivery{Attempt: fence.OperationAttempt, JobID: fence.JobID}, fence.OperationID,
		func(workDirectory string, artifact persistence.SourceAnalysisArtifact) error {
			recorded := artifact.StagedVersion()
			if artifact.ID != artifactID || !fileversion.Same(version.SizeBytes, version.MTime, recorded.SizeBytes, recorded.MTime) {
				return errors.New("staged audio version could not be verified")
			}
			_, removeErr := cleaner.RemoveRegisteredVersion(retireCtx, workDirectory, artifact.RelativeOutputPath, recorded)
			return removeErr
		})
	if err != nil {
		slog.WarnContext(ctx, "retire used source analysis artifact", "work_id", fence.WorkID, "operation_id", fence.OperationID, "reason", classifyBackgroundError(err))
	}
}

func (worker *SourceAnalysisWorker) invalidateChangedInput(ctx context.Context, operation *persistence.Operation, jobID int64, executions []persistence.SourceAnalysisExecution, claims map[persistence.SourceStepName]int, cause error, changedSteps ...persistence.SourceStepName) error {
	step := persistence.SourceStepName("")
	if len(changedSteps) != 0 {
		step = changedSteps[0]
	}
	if step == "" {
		for _, candidate := range []persistence.SourceStepName{persistence.SourceStepSHA256, persistence.SourceStepProbe, persistence.SourceStepFingerprint, persistence.SourceStepMetadata} {
			if claims[candidate] > 0 {
				step = candidate
				break
			}
		}
	}
	if step == "" || claims[step] <= 0 {
		return fmt.Errorf("source analysis input changed without a claimed step")
	}
	if err := worker.repository.InvalidateSourceAnalysisWork(ctx, persistence.SourceStepClaim{
		WorkID: executions[0].Work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, Step: step,
	}, claims[step]); err != nil {
		return fmt.Errorf("invalidate changed source analysis work: %w", err)
	}
	if facts := deliverydiagnostic.FactsOf(cause); facts.Reason == deliverydiagnostic.ReasonFileVersionUnavailable {
		return deliverydiagnostic.WithFacts(service.ErrSourceAnalysisInputChanged, facts)
	}
	if deliverydiagnostic.HasInputChange(cause) {
		return deliverydiagnostic.WithFacts(service.ErrSourceAnalysisInputChanged, deliverydiagnostic.Facts{Reason: "inputs_changed"})
	}
	if errors.Is(cause, service.ErrSourceAnalysisInputMissing) {
		return deliverydiagnostic.WithFacts(service.ErrSourceAnalysisInputChanged, deliverydiagnostic.Facts{Reason: deliverydiagnostic.ReasonSourcePathUnavailable})
	}
	return service.ErrSourceAnalysisInputChanged
}

func (worker *SourceAnalysisWorker) failClaimedSteps(ctx context.Context, operation *persistence.Operation, jobID int64, executions []persistence.SourceAnalysisExecution, claims map[persistence.SourceStepName]int, safe string, facts deliverydiagnostic.Facts) error {
	var failures []error
	for _, execution := range executions {
		step := persistence.SourceStepName(execution.Step.Step)
		if attempt := claims[step]; attempt > 0 {
			failures = append(failures, worker.failStep(ctx, operation, execution, step, attempt, jobID, safe, facts))
		}
	}
	return errors.Join(failures...)
}

func (worker *SourceAnalysisWorker) applyPreparedStep(ctx context.Context, operation *persistence.Operation, snapshot persistence.SourceAnalysisOperationSnapshot, jobID int64, execution persistence.SourceAnalysisExecution, attempt int, work *persistence.SourceAnalysisWork, step persistence.SourceStepName, prepared service.SourceAnalysisPreparation) (_ *domain.MediaVariantID, result error) {
	started := time.Now()
	defer func() {
		reason := maintenanceReason(result)
		var failure *sourceAnalysisStepFailure
		if errors.As(result, &failure) {
			reason = "step_failed"
		}
		logSourceAnalysisStep(ctx, persistence.SourceAnalysisArtifactFence{
			WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID,
		}, step, attempt, "store_step", started, reason, result != nil)
	}()
	fence := func() persistence.SourceStepFailure {
		return persistence.SourceStepFailure{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, StepAttempt: attempt, Step: step}
	}
	var err error
	switch step {
	case persistence.SourceStepSHA256:
		if prepared.SHA256.State != service.SourceAnalysisSucceeded {
			failure := fence()
			failure.SafeError = safeStepError(prepared.SHA256.SafeError, "The source digest could not be calculated.")
			return nil, worker.persistStepFailure(ctx, failure, prepared.SHA256.Diagnostic)
		}
		applied, applyErr := worker.repository.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, StepAttempt: attempt, SHA256: prepared.SHA256.Digest[:], CalculatedAt: time.Now().UTC(), Algorithm: "sha256"})
		if errors.Is(applyErr, persistence.ErrSourceDigestSizeConflict) {
			return nil, &sourceAnalysisStepFailure{safeError: applyErr.Error(), facts: analysisSaveDiagnostic("invalid_input")}
		}
		err = applyErr
		if err == nil && applied != nil {
			digest := applied.ID
			return &digest, nil
		}
		if err == nil {
			err = fmt.Errorf("applied source digest is unavailable")
		}
	case persistence.SourceStepProbe:
		if prepared.Probe.State == service.SourceAnalysisFailed || prepared.Probe.Result == nil || prepared.Probe.Result.AnalysisPolicyVersion == nil || prepared.Probe.Result.FFProbeVersion == nil || prepared.Probe.Result.InspectedAt == nil {
			failure := fence()
			failure.SafeError = safeStepError(prepared.Probe.SafeError, "The technical analysis could not be completed.")
			if snapshot.CacheOnlyReuse != nil && *snapshot.CacheOnlyReuse {
				failure.SafeError = "No cached technical analysis is available for the selected version."
			}
			facts := prepared.Probe.Diagnostic
			facts.FillMissing(analysisMissingResult(prepared.Probe.State))
			return nil, worker.persistStepFailure(ctx, failure, facts)
		}
		result := prepared.Probe.Result
		if prepared.Probe.State == service.SourceAnalysisCacheHit {
			_, err = worker.repository.ReuseSourceProbe(ctx, persistence.SourceStepClaim{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, Step: step}, attempt, result.ID, *result.FFProbeVersion, *result.AnalysisPolicyVersion)
			return nil, err
		}
		_, err = worker.repository.ApplySourceProbe(ctx, persistence.SourceProbeApply{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, StepAttempt: attempt, SizeBytes: work.SizeBytes, AnalysisPolicy: *result.AnalysisPolicyVersion, FFProbeVersion: *result.FFProbeVersion, FFProbeJSON: result.FFProbeJSON, ObservedTags: result.ObservedTags, InspectedAt: *result.InspectedAt, AudioStreamCount: prepared.Probe.AudioStreamCount})
	case persistence.SourceStepFingerprint:
		if prepared.Fingerprint.State == service.SourceAnalysisFailed || prepared.Fingerprint.Result == nil {
			failure := fence()
			failure.SafeError = safeStepError(prepared.Fingerprint.SafeError, "The fingerprint could not be calculated.")
			if snapshot.CacheOnlyReuse != nil && *snapshot.CacheOnlyReuse {
				failure.SafeError = "No cached fingerprint is available for the selected version."
			}
			facts := prepared.Fingerprint.Diagnostic
			facts.FillMissing(analysisMissingResult(prepared.Fingerprint.State))
			return nil, worker.persistStepFailure(ctx, failure, facts)
		}
		if prepared.Fingerprint.State == service.SourceAnalysisCacheHit {
			_, err = worker.repository.ReuseSourceFingerprint(ctx, persistence.SourceStepClaim{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, Step: step}, attempt)
			return nil, err
		}
		_, err = worker.repository.ApplySourceFingerprint(ctx, persistence.SourceFingerprintApply{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, StepAttempt: attempt, Result: *prepared.Fingerprint.Result})
	case persistence.SourceStepMetadata:
		if prepared.Metadata.State != service.SourceAnalysisSucceeded || prepared.Metadata.Capture == nil {
			failure := fence()
			failure.SafeError = safeStepError(prepared.Metadata.SafeError, "Source metadata could not be read.")
			facts := prepared.Metadata.Diagnostic
			facts.FillMissing(analysisMissingResult(prepared.Metadata.State))
			return nil, worker.persistStepFailure(ctx, failure, facts)
		}
		capture := prepared.Metadata.Capture
		tags, marshalErr := json.Marshal(capture.Tags)
		if marshalErr != nil {
			failure := fence()
			failure.SafeError = "The metadata result could not be saved. The previous result is unchanged."
			return nil, worker.persistStepFailure(ctx, failure, analysisSaveDiagnostic("encode_failed"))
		}
		provenance, provenanceErr := json.Marshal(capture.Provenance)
		if provenanceErr != nil {
			failure := fence()
			failure.SafeError = "The metadata result could not be saved. The previous result is unchanged."
			return nil, worker.persistStepFailure(ctx, failure, analysisSaveDiagnostic("encode_failed"))
		}
		var properties json.RawMessage
		if capture.Properties != nil {
			properties, err = json.Marshal(capture.Properties)
			if err != nil {
				failure := fence()
				failure.SafeError = "The metadata result could not be saved. The previous result is unchanged."
				return nil, worker.persistStepFailure(ctx, failure, analysisSaveDiagnostic("encode_failed"))
			}
		}
		var coverObserved bool
		var coverData []byte
		var coverMIME string
		var coverError string
		if inspection := capture.CoverInspection; inspection != nil {
			coverObserved = inspection.Observed
			coverError = inspection.Error
			if inspection.Cover != nil {
				coverData = append([]byte(nil), inspection.Cover.Data...)
				coverMIME = inspection.Cover.MIME
			}
		}
		_, err = worker.repository.ApplySourceMetadata(ctx, persistence.SourceMetadataApply{WorkID: work.ID, OperationID: operation.ID,
			OperationAttempt: operation.Attempt, JobID: jobID, StepAttempt: attempt, ObservedTags: tags,
			Provenance: provenance, Properties: properties, CoverObserved: coverObserved, CoverError: coverError, CoverData: coverData, CoverMIME: coverMIME,
			ObservedAt: time.Now().UTC()})
	default:
		return nil, fmt.Errorf("unsupported source analysis step %q", step)
	}
	if err != nil {
		if errors.Is(err, persistence.ErrSourceAnalysisStale) {
			return nil, err
		}
		failure := fence()
		failure.SafeError = "The analysis result could not be saved. The previous result is unchanged."
		facts := describeDeliveryCause(err)
		facts.FillMissing(analysisSaveDiagnostic(""))
		return nil, worker.persistStepFailure(ctx, failure, facts)
	}
	return nil, nil
}

// sourceAnalysisExecutionGroup verifies that one delivery owns exactly one
// file's execution triples and orders its steps for claim and apply. Batch
// snapshots pin one work item and single-step deliveries pin one target work,
// so a delivery that spans more than one work is inconsistent and must not run.
func sourceAnalysisExecutionGroup(executions []persistence.SourceAnalysisExecution) ([]persistence.SourceAnalysisExecution, error) {
	if len(executions) == 0 {
		return nil, fmt.Errorf("source analysis delivery has no executions")
	}
	workID := executions[0].Work.ID
	if workID == uuid.Nil {
		return nil, fmt.Errorf("source analysis delivery has no work identity")
	}
	for _, execution := range executions[1:] {
		if execution.Work.ID != workID {
			return nil, fmt.Errorf("source analysis delivery spans multiple work items")
		}
	}
	sort.Slice(executions, func(i, j int) bool {
		return stepOrder(persistence.SourceStepName(executions[i].Step.Step)) < stepOrder(persistence.SourceStepName(executions[j].Step.Step))
	})
	return executions, nil
}

func stepOrder(step persistence.SourceStepName) int {
	switch step {
	case persistence.SourceStepSHA256:
		return 0
	case persistence.SourceStepProbe:
		return 1
	case persistence.SourceStepFingerprint:
		return 2
	default:
		return 3
	}
}

func (worker *SourceAnalysisWorker) preparerConfig(ctx context.Context, snapshot persistence.SourceAnalysisOperationSnapshot, work *persistence.SourceAnalysisWork, operationID uuid.UUID, operationAttempt int, jobID int64, steps ...persistence.SourceStepName) (service.SourceAnalysisPreparerConfig, error) {
	config := service.SourceAnalysisPreparerConfig{Cache: worker.repository, AnalysisPolicy: persistence.SourceAnalysisPolicyVersion}
	needsProbe, needsFingerprint := false, false
	for _, step := range steps {
		needsProbe = needsProbe || step == persistence.SourceStepProbe
		needsFingerprint = needsFingerprint || step == persistence.SourceStepFingerprint
	}
	if !needsProbe && !needsFingerprint {
		return config, nil
	}
	if snapshot.CacheOnlyReuse != nil && *snapshot.CacheOnlyReuse {
		if needsProbe {
			config.FFProbeVersion = snapshot.CacheOnlyFFProbeVersion
			config.ProbeFactory = func(string) (service.SourceAnalysisProbe, error) {
				return nil, fmt.Errorf("cache-only reuse cannot execute ffprobe")
			}
		}
		if needsFingerprint {
			config.FPCalcVersion.Version = snapshot.CacheOnlyFPCalcVersion
			config.FingerprinterFactory = func(string) (service.SourceAnalysisFingerprinter, error) {
				return nil, fmt.Errorf("cache-only reuse cannot execute fpcalc")
			}
		}
		return config, nil
	}
	root, ok, err := worker.toolsDirectory.GetToolsDirectory(ctx)
	if err != nil {
		return config, fmt.Errorf("managed tools root unavailable: %w", err)
	}
	if !ok || root == "" {
		return config, fmt.Errorf("managed tools root unavailable")
	}
	selected := make(map[persistence.SourceStepName]*persistence.SourceAnalysisToolSelection)
	for index := range snapshot.Tools {
		tool := &snapshot.Tools[index]
		if tool.Executable == "ffprobe" {
			selected[persistence.SourceStepProbe] = tool
		}
		if tool.Executable == "fpcalc" {
			selected[persistence.SourceStepFingerprint] = tool
		}
	}
	config.Hold = func(ctx context.Context, requested service.SourceAnalysisStep) (func(), error) {
		step := persistence.SourceStepName(requested)
		selection := selected[step]
		if selection == nil {
			return nil, fmt.Errorf("pinned tool selection is unavailable")
		}
		return func() {}, worker.repository.CheckNormalizedSourceAnalysisToolHold(ctx, operationID, selection.InstallationID, operationAttempt, jobID, string(step))
	}
	if needsProbe {
		selection := selected[persistence.SourceStepProbe]
		config.ProbeFactory = func(string) (service.SourceAnalysisProbe, error) {
			return nil, fmt.Errorf("pinned ffprobe selection is unavailable")
		}
		if selection == nil {
			if !needsFingerprint {
				return config, fmt.Errorf("pinned ffprobe selection is unavailable")
			}
		} else {
			config.FFProbeVersion = selection.VersionBanner
			base := filepath.Join(root, filepath.FromSlash(selection.RelativePath))
			executable := filepath.Join(base, selection.Executable)
			if worker.platform.Platform.GOOS == "windows" {
				executable += ".exe"
			}
			if filepath.IsAbs(executable) && pathInside(root, executable) {
				config.ProbeExecutable = executable
				// Installation verification supplies the cache version. Analysis
				// starts ffprobe only to probe the input.
				config.ProbeFactory = func(path string) (service.SourceAnalysisProbe, error) { return tools.NewFFProbe(path) }
			} else if !needsFingerprint {
				return config, fmt.Errorf("pinned ffprobe path is invalid")
			}
		}
		config.ProbeResult = persistence.MediaProbeResult{ID: uuid.New(), SizeBytes: work.SizeBytes, AppliedOperationID: uuidPointer(operationID), ObservedTags: []byte(`{}`)}
	}
	if needsFingerprint {
		selection := selected[persistence.SourceStepFingerprint]
		config.FingerprinterFactory = func(string) (service.SourceAnalysisFingerprinter, error) {
			return nil, fmt.Errorf("pinned fpcalc selection is unavailable")
		}
		if selection == nil {
			if !needsProbe {
				return config, fmt.Errorf("pinned fpcalc selection is unavailable")
			}
		} else {
			// Preserve the selected version for a cache lookup; bad runner metadata must
			// only fail this step, and a cache hit does not need a tool invocation.
			config.FPCalcVersion.Version = selection.Version
			base := filepath.Join(root, filepath.FromSlash(selection.RelativePath))
			executable := filepath.Join(base, selection.Executable)
			if worker.platform.Platform.GOOS == "windows" {
				executable += ".exe"
			}
			if filepath.IsAbs(executable) && pathInside(root, executable) && selection.Version != "" {
				config.FPCalcExecutable = executable
				config.FPCalcVersion = tools.FPCalcVersion{Version: selection.Version, Banner: selection.VersionBanner}
				config.FingerprinterFactory = func(path string) (service.SourceAnalysisFingerprinter, error) { return tools.NewFPCalc(path) }
				config.FingerprintResult = persistence.SourceFingerprintResult{ID: uuid.New(), VersionBanner: selection.VersionBanner, FPCalcVersion: selection.Version, AlgorithmNamespace: "chromaprint", ParserContractVersion: 1, AppliedOperationID: operationID}
			} else if !needsProbe {
				return config, fmt.Errorf("pinned fpcalc metadata is invalid")
			}
		}
	}
	return config, nil
}

func (worker *SourceAnalysisWorker) failStep(ctx context.Context, operation *persistence.Operation, execution persistence.SourceAnalysisExecution, step persistence.SourceStepName, attempt int, jobID int64, safe string, facts deliverydiagnostic.Facts) error {
	return worker.persistStepFailure(ctx, persistence.SourceStepFailure{
		WorkID: execution.Work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt,
		JobID: jobID, StepAttempt: attempt, Step: step, SafeError: safe,
	}, facts)
}

type sourceAnalysisStepFailure struct {
	safeError string
	facts     deliverydiagnostic.Facts
}

func (failure *sourceAnalysisStepFailure) Error() string { return failure.safeError }

func safeAnalysisReadFailure(err error, fallback string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "Reading the source file timed out. Retry the failed steps."
	}
	return fallback
}

func logSourceAnalysisComputation(ctx context.Context, fence persistence.SourceAnalysisArtifactFence, step persistence.SourceStepName, attempt int, started time.Time, state service.SourceAnalysisOutcomeState) {
	reason := "reason_unknown"
	switch state {
	case service.SourceAnalysisSucceeded:
		reason = "ok"
	case service.SourceAnalysisCacheHit:
		reason = "cache_hit"
	case service.SourceAnalysisFailed:
		reason = "step_failed"
	}
	logSourceAnalysisStep(ctx, fence, step, attempt, "compute_step", started, reason, reason != "ok" && reason != "cache_hit")
}

func logSourceAnalysisStep(ctx context.Context, fence persistence.SourceAnalysisArtifactFence, step persistence.SourceStepName, attempt int, stage string, started time.Time, reason string, failed bool) {
	level := slog.LevelDebug
	if failed {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "source analysis stage completed", "work_id", fence.WorkID, "operation_id", fence.OperationID,
		"application_attempt", fence.OperationAttempt, "job_id", fence.JobID, "step", step, "step_attempt", attempt,
		"stage", stage, "reason", reason, "duration_ms", time.Since(started).Milliseconds())
}

func (worker *SourceAnalysisWorker) persistStepFailure(ctx context.Context, failure persistence.SourceStepFailure, facts deliverydiagnostic.Facts) error {
	if err := worker.repository.FailSourceAnalysisStep(ctx, failure); err != nil {
		return err
	}
	return &sourceAnalysisStepFailure{safeError: failure.SafeError, facts: facts}
}

func (worker *SourceAnalysisWorker) terminalFailure(ctx context.Context, operation *persistence.Operation, jobID int64, stage, safe string, facts deliverydiagnostic.Facts) error {
	return worker.settleDelivery(ctx, operation, jobID, "failed", stage, safe, facts)
}

func (worker *SourceAnalysisWorker) settleDelivery(ctx context.Context, operation *persistence.Operation, jobID int64, state, stage, safe string, facts deliverydiagnostic.Facts) error {
	delivery := persistence.SourceAnalysisOperationDelivery{Attempt: operation.Attempt, JobID: jobID, Failure: facts}
	if err := worker.repository.SettleNormalizedSourceAnalysisDelivery(ctx, operation.ID, delivery, state, stage, safe); err != nil {
		return err
	}
	worker.finishNormalizedDelivery(ctx, operation)
	return nil
}

func invalidAnalysisDiagnostic() deliverydiagnostic.Facts {
	return deliverydiagnostic.Facts{
		Reason: "invalid_input", Stage: deliverydiagnostic.StageReadingState,
		Role: deliverydiagnostic.RoleSource, NextStep: deliverydiagnostic.NextCheckInputs,
	}
}

func analysisInputDiagnostic(err error, stage deliverydiagnostic.Stage) deliverydiagnostic.Facts {
	facts := describeDeliveryCause(err)
	facts.FillMissing(deliverydiagnostic.Facts{Stage: stage, Role: deliverydiagnostic.RoleSourceFile})
	if facts.Stage == deliverydiagnostic.StagePreparingFile {
		facts.FillMissing(deliverydiagnostic.Facts{Action: deliverydiagnostic.ActionPrepareFile})
	}
	switch {
	case errors.Is(err, os.ErrPermission):
		facts.Reason = deliverydiagnostic.ReasonPermissionDenied
		facts.NextStep = deliverydiagnostic.NextCheckPermissions
	case facts.Reason == "reason_unknown" && errors.Is(err, os.ErrNotExist):
		facts.Reason = "filesystem_error"
		facts.NextStep = deliverydiagnostic.NextCheckInputs
	case errors.Is(err, service.ErrSourceAnalysisInputChanged):
		facts.RetryCondition = deliverydiagnostic.RetryInputsRefreshed
		facts.NextStep = deliverydiagnostic.NextCheckInputs
	}
	return facts
}

func analysisMissingResult(state service.SourceAnalysisOutcomeState) deliverydiagnostic.Facts {
	switch state {
	case service.SourceAnalysisSucceeded, service.SourceAnalysisCacheHit:
		return deliverydiagnostic.Facts{Reason: "invalid_response"}
	case service.SourceAnalysisDeferred:
		return deliverydiagnostic.Facts{Reason: "resource_busy", Role: deliverydiagnostic.RoleTool,
			RetryCondition: deliverydiagnostic.RetryResourceAvailable, NextStep: deliverydiagnostic.NextWait}
	default:
		return deliverydiagnostic.Facts{}
	}
}

func analysisSaveDiagnostic(reason string) deliverydiagnostic.Facts {
	return deliverydiagnostic.Facts{
		Reason: reason, Action: deliverydiagnostic.ActionPersistResult,
		Stage: deliverydiagnostic.StageSavingResult, Role: deliverydiagnostic.RoleSource,
	}
}

func (worker *SourceAnalysisWorker) finishNormalizedDelivery(ctx context.Context, operation *persistence.Operation) {
	worker.operations.Notify(operation.ID)
	worker.wakePending(ctx, operation)
}

// wakePending admits the next pending batch for the operation's root after its
// terminal settlement committed. Admission is best-effort infrastructure: a
// downstream error is logged as a safe warning and never returned, so a
// committed terminal operation stays terminal and River does not rerun this
// delivery. A stale delivery never reaches here because its settlement fails.
func (worker *SourceAnalysisWorker) wakePending(ctx context.Context, operation *persistence.Operation) {
	if worker.pendingDispatcher == nil || operation == nil || operation.TargetSourceRootID == nil {
		return
	}
	if _, err := worker.pendingDispatcher.AdmitPending(ctx, *operation.TargetSourceRootID); err != nil {
		slog.WarnContext(ctx, "source analysis pending admission failed", "operation", operation.ID, "root", *operation.TargetSourceRootID)
	}
}

func (worker *SourceAnalysisWorker) ready(ctx context.Context) error {
	if worker.platform.Diagnostic || !worker.platform.Platform.Supported() {
		return deliverydiagnostic.WithFacts(fmt.Errorf("the instance platform is not usable"), deliverydiagnostic.Facts{
			Stage: deliverydiagnostic.StageReadingState, NextStep: deliverydiagnostic.NextCheckInputs,
		})
	}
	completed, err := worker.runtimeSettings.SetupCompleted(ctx)
	if err != nil {
		return deliverydiagnostic.WithFacts(fmt.Errorf("read setup completion: %w", err), deliverydiagnostic.Facts{
			Stage: deliverydiagnostic.StageReadingState,
		})
	}
	if !completed {
		return deliverydiagnostic.WithFacts(fmt.Errorf("setup is not complete"), deliverydiagnostic.Facts{
			Reason: "dependency_pending", Stage: deliverydiagnostic.StageReadingState,
			RetryCondition: deliverydiagnostic.RetryDependencyReady, NextStep: deliverydiagnostic.NextWait,
		})
	}
	return nil
}

func analysisTargets(step persistence.SourceStepName) service.SourceAnalysisTarget {
	switch step {
	case persistence.SourceStepSHA256:
		return service.SourceAnalysisTargetSHA256
	case persistence.SourceStepProbe:
		return service.SourceAnalysisTargetProbe
	case persistence.SourceStepFingerprint:
		return service.SourceAnalysisTargetFingerprint
	case persistence.SourceStepMetadata:
		return service.SourceAnalysisTargetMetadata
	default:
		return 0
	}
}

func withoutAnalysisSteps(steps, removed []persistence.SourceStepName) []persistence.SourceStepName {
	filtered := make([]persistence.SourceStepName, 0, len(steps))
	for _, step := range steps {
		remove := false
		for _, candidate := range removed {
			if step == candidate {
				remove = true
				break
			}
		}
		if !remove {
			filtered = append(filtered, step)
		}
	}
	return filtered
}

func safeStepError(message, fallback string) string {
	if strings.TrimSpace(message) == "" {
		return fallback
	}
	return message
}

func uuidPointer(value uuid.UUID) *uuid.UUID { return &value }

func pathInside(root, candidate string) bool {
	relative, err := filepath.Rel(root, candidate)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

var _ river.Worker[service.SourceAnalysisJobArgs] = (*SourceAnalysisWorker)(nil)
