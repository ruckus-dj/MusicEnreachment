package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// ErrPublicationExecutionPanic deliberately omits the recovered value.
var ErrPublicationExecutionPanic = errors.New("publication execution panicked")

// CurrentFirstPublicationRetryError reports pre-file start contention after
// the executor successfully returned its delivery claim.
type CurrentFirstPublicationRetryError struct {
	Cause *persistence.CurrentFirstPublicationContentionError
}

func (err *CurrentFirstPublicationRetryError) Error() string { return err.Cause.Error() }
func (err *CurrentFirstPublicationRetryError) Unwrap() error { return err.Cause }

// PublicationExecutor owns the entry point for one River publication delivery.
type PublicationExecutor struct {
	repository     publicationExecutorRepository
	registry       *settings.Registry
	platform       tools.Platform
	coordinator    *publication.Coordinator
	bootUUID       uuid.UUID
	commands       PublicationCommandRunner
	stageValidator PublicationStageValidator
	metadata       PublicationMetadataWriter
	candidateJobs  persistence.RiverInserter
}

type publicationExecutorRepository interface {
	durableOrdinaryPublicationInstaller
	publicationPinnedToolsRepository
	publicationWorkspaceCheckpoints
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	ReadPublicationAttempt(context.Context, uuid.UUID) (*persistence.TrackPublicationAttempt, error)
	ClaimPublicationDelivery(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationDeliveryClaimOutcome, error)
	RegisterPublicationWorkspace(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationWorkspaceKind, string) (persistence.PublicationWorkspace, error)
	MarkPublicationDeliveryReturned(context.Context, persistence.PublicationDeliveryGuard) error
	PublicationPreparationInputs(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationInputs, bool, error)
	PublicationManualLyricsPreparationInputs(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationInputs, bool, error)
	PublicationAttemptCoverInputForDelivery(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationAttemptCoverInput, bool, error)
	PublicationSourceHoldForDelivery(context.Context, persistence.PublicationDeliveryGuard) (uuid.UUID, bool, error)
	CheckPublicationSourceHoldForDelivery(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) (persistence.PublicationSourceHold, bool, error)
	ReadPublicationObsoleteOutputCandidate(context.Context, persistence.PublicationDeliveryGuard, string) (*persistence.PublicationObsoleteOutputCandidate, error)
	CheckPublicationResultCurrent(context.Context, persistence.PublicationDeliveryGuard) (bool, error)
	CheckPublicationTargetReplacement(context.Context, persistence.PublicationDeliveryGuard, string) (bool, error)
	CommitPublicationResult(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationResult) (bool, error)
}

type currentFirstPublicationStarter interface {
	StartCurrentFirstPublication(context.Context, persistence.PublicationDeliveryGuard, bool, persistence.RiverInserter) (*persistence.TrackPublicationAttempt, bool, error)
}

var _ publicationExecutorRepository = (*persistence.SetupManagerRepository)(nil)

func NewPublicationExecutor(
	repository *persistence.SetupManagerRepository,
	registry *settings.Registry,
	platform tools.Platform,
	coordinator *publication.Coordinator,
	bootUUID uuid.UUID,
	commands PublicationCommandRunner,
) *PublicationExecutor {
	var repositoryDependency publicationExecutorRepository
	if repository != nil {
		repositoryDependency = repository
	}
	return newPublicationExecutor(repositoryDependency, registry, platform, coordinator, bootUUID, commands)
}

func newPublicationExecutor(
	repository publicationExecutorRepository,
	registry *settings.Registry,
	platform tools.Platform,
	coordinator *publication.Coordinator,
	bootUUID uuid.UUID,
	commands PublicationCommandRunner,
) *PublicationExecutor {
	return &PublicationExecutor{
		repository: repository, registry: registry, platform: platform,
		coordinator: coordinator, bootUUID: bootUUID, commands: commands,
	}
}

// ExecutePublicationDelivery reloads durable state using the operation ID in
// the River args. The actual River row identity is passed separately so an
// unrelated or stale job cannot claim the publication attempt.
func (executor *PublicationExecutor) ExecutePublicationDelivery(ctx context.Context, operationID uuid.UUID, riverJobID int64, riverAttempt int) (resultErr error) {
	return executor.executePublicationDelivery(ctx, operationID, riverJobID, riverAttempt, false)
}

// WithPreparedCandidateInserter wires the transactional prepare-to-install handoff.
func (executor *PublicationExecutor) WithPreparedCandidateInserter(client persistence.RiverInserter) *PublicationExecutor {
	executor.candidateJobs = client
	return executor
}

func (executor *PublicationExecutor) ExecutePublicationPreparationDelivery(ctx context.Context, operationID uuid.UUID, riverJobID int64, riverAttempt int) error {
	return executor.executePublicationDelivery(ctx, operationID, riverJobID, riverAttempt, true)
}

func (executor *PublicationExecutor) executePublicationDelivery(ctx context.Context, operationID uuid.UUID, riverJobID int64, riverAttempt int, prepare bool) (resultErr error) {
	if executor == nil || executor.repository == nil || executor.registry == nil || executor.coordinator == nil || executor.bootUUID == uuid.Nil || executor.commands == nil {
		return errors.New("publication executor dependencies are unavailable")
	}
	if operationID == uuid.Nil || riverJobID <= 0 || riverAttempt <= 0 {
		return errors.New("publication delivery identity is invalid")
	}
	var attemptedAt *time.Time
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok {
		if !stamp.Valid() || stamp.JobID != riverJobID || stamp.Attempt != riverAttempt {
			return errors.New("publication execution stamp does not match the delivery")
		}
		attemptedAt = &stamp.AttemptedAt
	}
	var releaseReset func()
	if !prepare {
		var err error
		releaseReset, err = executor.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Shared}})
		if err != nil {
			return err
		}
	}
	commands := newSimplePublicationTrackingRunner(executor.commands)
	var releaseResources func()
	defer func() {
		if commands.QuiescenceUnknown() {
			if resultErr == nil {
				resultErr = errors.New("publication command quiescence is unknown")
			}
			resultErr = filedecision.WithKind(resultErr, filedecision.RecoveryRequired)
			return
		}
		if releaseResources != nil {
			releaseResources()
		}
		if releaseReset != nil {
			releaseReset()
		}
	}()
	stopRead := provideractivity.ObserveExecution(ctx, provideractivity.StageReadingState)
	defer func() { stopRead(resultErr) }()
	operation, err := executor.repository.GetOperation(ctx, operationID)
	if err != nil {
		return fmt.Errorf("read publication operation: %w", err)
	}
	if operation == nil || operation.Kind != "publish_track_v1" {
		return errors.New("publication River job does not match the running operation")
	}
	if operation.RiverJobID == nil || *operation.RiverJobID != riverJobID {
		if prepare {
			// A crash after handoff but before River acknowledges this job
			// must not run preparation a second time.
			return nil
		}
		return errors.New("publication River job does not match the running operation")
	}
	// River may redeliver after the database transaction committed but before
	// River recorded the successful return. The attempt is intentionally gone at
	// this point; the operation is the durable completion receipt.
	if operation.State == "succeeded" {
		return nil
	}
	if operation.State == "failed" && operation.Stage == persistence.CurrentFirstPublicationReturnedStage {
		// The guarded return transaction already recorded the outcome. A River
		// retry must neither recreate the old attempt nor report it published.
		return nil
	}
	if (operation.State != "queued" && operation.State != "running") || operation.Attempt <= 0 {
		return errors.New("publication River job does not match the running operation")
	}
	attempt, err := executor.repository.ReadPublicationAttempt(ctx, operationID)
	stopRead(err)
	if err != nil {
		return fmt.Errorf("read publication attempt: %w", err)
	}
	// A permit advances the attempt to exposing before native work. Only
	// installer deliveries may reopen that attempt for lease-bound recovery.
	if attempt == nil || attempt.Phase != "queued" && attempt.Phase != "preparing" && (prepare || attempt.Phase != "exposing") {
		return errors.New("publication attempt is unavailable")
	}
	admittedPhase := attempt.Phase
	if attempt.CurrentFirstScope != nil && !prepare && attempt.PreparedCandidate == nil {
		return errors.New("current first publication installation requires a prepared candidate")
	}
	input, err := persistence.DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return fmt.Errorf("decode frozen publication inputs: %w", err)
	}
	currentSourceRepublish := input.SourceRepublish != nil && input.SourceRepublish.OutputRoot != ""
	manualRewrite := input.ManualLyrics != nil || input.ManualCover != nil
	if input.ManualLyrics != nil {
		if attempt.IntentKind != "rewrite" || input.IntentKind != "rewrite" || input.Rewrite == nil || input.Format != publication.AudioFormatSource || !manualLyricsAudioSupported(input.Rewrite.AudioFacts) {
			return errors.New("manual lyrics publication requires a supported current-container rewrite")
		}
	}
	currentFirstPreparation := prepare && attempt.CurrentFirstScope != nil
	var outputPath string
	var root sourcefs.OutputDirectory
	openOutput := func() error {
		path, configured, err := executor.registry.GetOutputDirectory(ctx)
		if err != nil || !configured || !filepath.IsAbs(path) {
			return errors.Join(errors.New("publication output directory is unavailable"), err)
		}
		outputPath = path
		root, err = sourcefs.NewOutputOpener().OpenRoot(ctx, outputPath)
		if err != nil {
			return fmt.Errorf("open publication output directory: %w", err)
		}
		return nil
	}
	if !currentFirstPreparation {
		if err := openOutput(); err != nil {
			return err
		}
		if currentSourceRepublish && filepath.Clean(outputPath) != input.SourceRepublish.OutputRoot ||
			attempt.CurrentFirstScope != nil && filepath.Clean(outputPath) != attempt.CurrentFirstScope.Namespace.OutputRoot ||
			attempt.ManualRewriteStart != nil && filepath.Clean(outputPath) != attempt.ManualRewriteStart.OutputRoot ||
			attempt.ExecutionStart != nil && filepath.Clean(outputPath) != attempt.ExecutionStart.OutputRoot {
			return persistence.ErrPublicationAdmissionConflict
		}
	}
	defer func() {
		if root != nil {
			resultErr = joinPublicationUnwindError(resultErr, root.Close())
		}
	}()
	guard := persistence.PublicationDeliveryGuard{
		OperationID: operationID, ApplicationAttempt: operation.Attempt,
		RiverJobID: riverJobID, RiverAttempt: riverAttempt, RiverAttemptedAt: attemptedAt, RiverQueue: publication.Queue,
		ClaimUUID: uuid.New(), BootUUID: executor.bootUUID, DeliveryToken: uuid.NewString(),
		Epoch: attempt.Epoch, CandidateGeneration: attempt.CandidateGeneration, ExpectedPositionID: attempt.PositionID,
	}
	if prepare {
		guard.RiverQueue = publication.PreparationQueue
	}
	if attempt.CurrentFirstScope != nil {
		planner := persistence.CurrentFirstPublicationPlanner(executor.planCurrentFirstExecution)
		guard.PlanCurrentFirst = &planner
	}
	if currentSourceRepublish {
		planner := persistence.CurrentSourceRepublishPlanner(executor.planCurrentSourceRepublish)
		guard.PlanSourceRepublish = &planner
	}
	// A repeated River delivery can replace a durable claim, so keep native
	// work for this position serialized until it is known to have returned.
	// Source mutation is fenced by the durable source hold, not a root mutex.
	release, err := executor.coordinator.Acquire(ctx, []publication.ResourceLock{
		{Key: "publication-delivery-position:" + attempt.PositionID.String(), Mode: publication.Exclusive},
	})
	if err != nil {
		return err
	}
	releaseResources = release
	var preparedWork *publicationStagingCandidate
	var ordinaryWork *simplePublicationStaging
	var ordinaryReceipt *persistence.OrdinaryPublicationInstallReceipt
	if !prepare && attempt.PreparedCandidate == nil {
		ordinaryReceipt, err = executor.repository.PendingOrdinaryPublicationInstall(ctx, guard)
		if err != nil {
			return err
		}
		if ordinaryReceipt == nil && admittedPhase == "exposing" {
			// An abort or finish may have committed between reading the
			// attempt and reading its permit. Do not prepare from that view.
			return filedecision.WithKind(river.JobSnooze(time.Second), filedecision.Wait)
		}
		if ordinaryReceipt != nil {
			// Pin the private marker before acquiring the durable claim. Native
			// candidate/target evidence is inspected only after taking the
			// writer keys below; matching predecessor authority needs the claim.
			ordinaryWork, err = openOrdinaryInstallRecovery(ctx, root, outputPath, ordinaryReceipt)
			if err != nil {
				if errors.Is(err, errSimplePublicationStagingBusy) {
					return errors.Join(err, river.JobSnooze(time.Second))
				}
				return err
			}
			defer func() { resultErr = joinPublicationUnwindError(resultErr, ordinaryWork.close()) }()
			guard.OrdinaryInstallLeaseToken = ordinaryReceipt.Token
		}
	}
	if !prepare && attempt.PreparedCandidate != nil {
		preparedWork, err = openPreparedInstall(ctx, root, outputPath, attempt.PreparedCandidate)
		if err != nil {
			return err
		}
		defer func() {
			resultErr = joinPublicationUnwindError(resultErr, errors.Join(preparedWork.releaseInstallLease(), preparedWork.dir.Close(), preparedWork.staging.close()))
		}()
		guard.PreparedCandidateLeaseDirectory = preparedWork.name
	}
	claim, err := executor.repository.ClaimPublicationDelivery(ctx, guard)
	if err != nil || claim != persistence.PublicationDeliveryAcquired && claim != persistence.PublicationDeliveryInterrupted &&
		claim != persistence.PublicationDeliverySourceRepublishRecovery && claim != persistence.PublicationDeliveryReprepare {
		cause := errors.Join(err, errors.New("publication delivery claim was not acquired"))
		switch {
		case err == nil && claim == persistence.PublicationDeliveryAlreadyOwned:
			return filedecision.WithKind(cause, filedecision.Wait)
		case errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending), ordinaryReceipt != nil:
			// A mismatched own permit is not an endpoint wait.
			return filedecision.WithKind(cause, filedecision.RecoveryRequired)
		default:
			return cause
		}
	}
	var startContention *persistence.CurrentFirstPublicationContentionError
	defer func() {
		if commands.QuiescenceUnknown() {
			return
		}
		markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := executor.repository.MarkPublicationDeliveryReturned(markCtx, guard); err != nil {
			// A terminal result needs confirmation that the exact delivery returned.
			resultErr = joinPublicationUnwindError(resultErr, err)
			return
		}
		if startContention != nil && resultErr == startContention {
			resultErr = &CurrentFirstPublicationRetryError{Cause: startContention}
		}
	}()
	defer func() {
		if recover() != nil {
			resultErr = ErrPublicationExecutionPanic
		}
	}()
	if ordinaryWork != nil {
		// The receipt belongs to the started execution, not necessarily the
		// original confirmation (notably for current-read republish). This
		// delivery may have read the attempt before the native writer returned.
		attempt, err = executor.repository.ReadPublicationAttempt(ctx, operationID)
		if err != nil || attempt == nil || attempt.PositionID != guard.ExpectedPositionID ||
			attempt.Epoch != guard.Epoch || attempt.CandidateGeneration != guard.CandidateGeneration {
			return filedecision.WithKind(errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending), filedecision.RecoveryRequired)
		}
		switch {
		case attempt.ExecutionStart != nil:
			input = attempt.ExecutionStart.Inputs
		case attempt.ManualRewriteStart != nil:
			input = attempt.ManualRewriteStart.Inputs
		case attempt.SourceRepublishStart != nil:
			input = attempt.SourceRepublishStart.Inputs
		}
		move, err := executor.readPublicationMatchingMove(ctx, attempt, input, guard)
		if err != nil {
			return filedecision.WithKind(errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending), filedecision.RecoveryRequired)
		}
		release, err := executor.acquirePublicationWriter(ctx, attempt, input, move)
		if err != nil {
			return filedecision.WithKind(err, filedecision.RecoveryRequired)
		}
		defer release()
		if err := executor.verifyPublicationWriterSnapshot(ctx, guard, attempt, root, outputPath); err != nil {
			return filedecision.WithKind(errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending), filedecision.RecoveryRequired)
		}
		liveMove, err := executor.readPublicationMatchingMove(ctx, attempt, input, guard)
		if err != nil || !sameMatchingMoveWriterWitness(move, liveMove) {
			return filedecision.WithKind(errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending), filedecision.RecoveryRequired)
		}
		if err := verifyOrdinaryRecoveryPaths(attempt, input, move, ordinaryReceipt); err != nil {
			return err
		}
		settled, err := recoverOrdinaryInstall(ctx, executor.repository, guard, ordinaryWork, ordinaryReceipt)
		if err != nil || settled {
			return err
		}
		// The file provably did not move. Give the next delivery a clean
		// start so it revalidates the live plan before authorizing a rename.
		return filedecision.WithKind(river.JobSnooze(time.Second), filedecision.Wait)
	}
	if input.SourceRepublish != nil && !currentSourceRepublish && claim != persistence.PublicationDeliverySourceRepublishRecovery {
		return errors.New("source republish has no confirmed output root; confirm a new publication")
	}
	var authorizedObservedSourceRepublishTarget persistence.PublicationFileIdentity
	if claim == persistence.PublicationDeliverySourceRepublishRecovery {
		attempt, err = executor.repository.ReadPublicationAttempt(ctx, operationID)
		if err != nil || attempt == nil || attempt.ResumeMode != persistence.PublicationResumeModeInspectSourceRepublishTarget {
			return errors.Join(err, errors.New("source-republish recovery attempt is unavailable"))
		}
	}
	if currentFirstPreparation {
		starter, ok := executor.repository.(currentFirstPublicationStarter)
		if !ok {
			return errors.New("current first publication start is unavailable")
		}
		// In-place refresh cannot switch the held physical source. Inspect its
		// pinned path and stamp before freezing worker-start facts. Copying later
		// rechecks the stamp on the actual native handle used for the candidate.
		ready, err := currentFirstPhysicalSourceReady(ctx, input.Audio)
		if err != nil {
			return err
		}
		started, returned, err := starter.StartCurrentFirstPublication(ctx, guard, ready, executor.candidateJobs)
		if err != nil {
			startContention, _ = err.(*persistence.CurrentFirstPublicationContentionError)
			return err
		}
		if returned {
			return nil
		}
		if started == nil || started.CurrentFirstStart == nil {
			return persistence.ErrPublicationAdmissionConflict
		}
		attempt = started
		if err := openOutput(); err != nil {
			return err
		}
		if filepath.Clean(outputPath) != attempt.CurrentFirstScope.Namespace.OutputRoot {
			return persistence.ErrPublicationAdmissionConflict
		}
	}
	starter, currentExecution := executor.repository.(interface {
		StartCurrentPublicationExecution(context.Context, persistence.PublicationDeliveryGuard, string,
			persistence.ManualRewriteToolSelector, persistence.CurrentPublicationMoveQualityCheck, persistence.RiverInserter) (*persistence.TrackPublicationAttempt, error)
	})
	if input.AutomaticLyricsRetry != nil && !currentExecution {
		return errors.New("automatic lyrics retry requires a guarded publication start")
	}
	if attempt.CurrentFirstScope == nil && (manualRewrite || currentSourceRepublish ||
		currentExecution && (input.ProviderTags != nil || input.AutomaticLyricsRetry != nil || input.AudioUpgrade != nil || input.Audio != nil && attempt.ExpectedGeneration == nil)) {
		// The receipt may have been committed by the previous delivery while
		// this one was waiting for the position or acquiring its claim.
		attempt, err = executor.repository.ReadPublicationAttempt(ctx, operationID)
		if err != nil || attempt == nil {
			return errors.Join(err, persistence.ErrPublicationAdmissionConflict)
		}
		if attempt.ExecutionStart != nil && filepath.Clean(outputPath) != attempt.ExecutionStart.OutputRoot ||
			attempt.ManualRewriteStart != nil && filepath.Clean(outputPath) != attempt.ManualRewriteStart.OutputRoot {
			return persistence.ErrPublicationAdmissionConflict
		}
	}
	if attempt.SourceRepublishStart != nil && attempt.SourceRepublishStart.Candidate != nil &&
		claim != persistence.PublicationDeliverySourceRepublishRecovery {
		return filedecision.WithKind(persistence.ErrOrdinaryPublicationInstallPending, filedecision.RecoveryRequired)
	}
	startCurrentExecution := func() (bool, error) {
		started, err := starter.StartCurrentPublicationExecution(ctx, guard, outputPath, func(installation *persistence.ToolInstallation) ([]persistence.SourceAnalysisToolSelection, error) {
			return selectedFFmpegPairFromInstallation(installation, executor.platform)
		}, matchingRecheckMovedQuality, executor.candidateJobs)
		if err != nil {
			return false, err
		}
		if started == nil {
			return false, nil // Asset handoff or a settled no-op.
		}
		if started.ExecutionStart == nil {
			return false, persistence.ErrPublicationAdmissionConflict
		}
		attempt, input = started, started.ExecutionStart.Inputs
		return true, nil
	}
	hasNativeReceipt := attempt.ExecutionStart != nil && attempt.ExecutionStart.NativeResult != nil
	startRewrite := currentExecution && (input.ProviderTags != nil || input.AutomaticLyricsRetry != nil) && attempt.PreparedCandidate == nil
	if !hasNativeReceipt && (startRewrite || currentExecution && attempt.PreparedCandidate == nil && prepare && input.AudioUpgrade != nil) {
		if ready, err := startCurrentExecution(); err != nil || !ready {
			return err
		}
	}
	var guarded persistence.PublicationInputs
	var live bool
	if hasNativeReceipt {
		// Earlier native work belongs to its own projection. It is not
		// permission to prepare that old projection on this delivery.
		guarded, live = attempt.ExecutionStart.Inputs, true
	} else if currentSourceRepublish && claim != persistence.PublicationDeliverySourceRepublishRecovery {
		// The guarded start below binds the live plan; admission supplies
		// only the exact command and predecessor witness.
		guarded, live = input, true
	} else if currentSourceRepublish && attempt.SourceRepublishStart != nil {
		guarded, live = attempt.SourceRepublishStart.Inputs, true
	} else if input.ManualLyrics != nil {
		guarded, live, err = executor.repository.PublicationManualLyricsPreparationInputs(ctx, guard)
	} else {
		guarded, live, err = executor.repository.PublicationPreparationInputs(ctx, guard)
	}
	if err != nil || !live {
		return errors.Join(errors.New("publication frozen inputs are unavailable for this delivery"), err)
	}
	input = guarded
	if prepare || attempt.PreparedCandidate != nil {
		if input.Audio != nil && input.Audio.MatchingRecheckID != nil {
			// A cross-position move owns a sequential move receipt, not
			// the ordinary first-audio preparation and install workflow.
			return persistence.ErrPublicationAdmissionConflict
		}
		if prepare {
			stop := provideractivity.ObserveExecution(ctx, provideractivity.StagePreparingFile)
			defer func() { stop(resultErr) }()
			return executor.prepareFirstPublicationCandidate(ctx, attempt, input, guard, outputPath, root, commands)
		}
		releaseWriter, err := executor.acquirePublicationWriter(ctx, attempt, input, nil)
		if err != nil {
			return err
		}
		defer releaseWriter()
		if err := executor.verifyPublicationWriterSnapshot(ctx, guard, attempt, root, outputPath); err != nil {
			return err
		}
		stop := provideractivity.ObserveExecution(ctx, provideractivity.StageInstallingFile)
		defer func() { stop(resultErr) }()
		return executor.installFirstPublicationCandidate(ctx, attempt, input, guard, outputPath, root, preparedWork, releaseWriter)
	}
	if input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
		return errors.New("provider-tag refresh requires a prepared publication candidate")
	}
	matchingMove, err := executor.readPublicationMatchingMove(ctx, attempt, input, guard)
	if err != nil {
		return err
	}
	if hasNativeReceipt {
		recovered, err := executor.recoverCurrentPublicationNativeResult(ctx, attempt, guard, outputPath, root, matchingMove)
		if err != nil || recovered {
			return err
		}
	}
	recordedMatchingMove := matchingMove != nil && matchingMove.CandidatePayloadSHA256 != ""
	retryMatchingMove := matchingMove != nil && (recordedMatchingMove || claim == persistence.PublicationDeliveryInterrupted ||
		claim == persistence.PublicationDeliveryReprepare || admittedPhase != "queued" ||
		guard.ApplicationAttempt > 1 || guard.RiverAttempt > 1)
	retryAudioUpgrade := input.AudioUpgrade != nil && (claim == persistence.PublicationDeliveryReprepare ||
		admittedPhase != "queued" || guard.ApplicationAttempt > 1 || guard.RiverAttempt > 1)
	retryManualRewrite := attempt.ManualRewriteStart != nil && attempt.ManualRewriteStart.Candidate != nil
	projectedExecution := currentExecution && (input.ProviderTags != nil || input.AutomaticLyricsRetry != nil || input.AudioUpgrade != nil || matchingMove != nil) &&
		!recordedMatchingMove && !retryManualRewrite
	if !projectedExecution && (claim == persistence.PublicationDeliverySourceRepublishRecovery || claim == persistence.PublicationDeliveryInterrupted || retryMatchingMove || retryAudioUpgrade || retryManualRewrite) {
		// Recovery inspects the exact target under its writer keys. Settlement
		// still validates durable delivery and publication authority.
		resume, err := executor.recoverOrdinaryPublication(ctx, attempt, input, guard, outputPath, root, commands, matchingMove, claim, retryMatchingMove, retryAudioUpgrade, &authorizedObservedSourceRepublishTarget)
		if err != nil || !resume {
			return err
		}
		if retryManualRewrite && claim != persistence.PublicationDeliveryInterrupted {
			recovered, err := executor.recoverInterruptedTagRewrite(ctx, attempt, input, guard, outputPath, root, commands)
			if err != nil || recovered {
				return err
			}
		}
	}
	if input.SourceRepublish != nil && !currentSourceRepublish {
		// Keep evidence inspection for an interrupted delivery from before
		// current-read planning, but never execute its admitted projection.
		return errors.New("source republish recovery found no installed candidate; confirm a new publication")
	}
	if currentSourceRepublish {
		starter, ok := executor.repository.(currentSourceRepublishStarter)
		if !ok {
			return errors.New("current source republish start is unavailable")
		}
		start, err := starter.StartCurrentSourceRepublish(ctx, guard, authorizedObservedSourceRepublishTarget.SHA256 != "")
		if err != nil {
			var pending *sourceRepublishLyricsPending
			if errors.As(err, &pending) {
				return executor.enqueueSourceRepublishLyrics(ctx, pending)
			}
			return err
		}
		input = start.Inputs
		if start.Unchanged && authorizedObservedSourceRepublishTarget.SHA256 == "" {
			completed, err := executor.completeUnchangedSourceRepublish(ctx, starter, guard, attempt, root, start)
			if err != nil || completed {
				return err
			}
		}
	}
	if manualRewrite {
		starter, ok := executor.repository.(interface {
			StartCurrentManualRewrite(context.Context, persistence.PublicationDeliveryGuard, string, persistence.ManualRewriteToolSelector) (*persistence.CurrentManualRewriteStart, error)
		})
		if !ok {
			return errors.New("current manual rewrite start is unavailable")
		}
		start, err := starter.StartCurrentManualRewrite(ctx, guard, outputPath, func(installation *persistence.ToolInstallation) ([]persistence.SourceAnalysisToolSelection, error) {
			return selectedFFmpegPairFromInstallation(installation, executor.platform)
		})
		if err != nil {
			return err
		}
		attempt.ManualRewriteStart, input = start, start.Inputs
	}
	if currentExecution && (input.AudioUpgrade != nil || matchingMove != nil || startRewrite && hasNativeReceipt) {
		if ready, err := startCurrentExecution(); err != nil || !ready {
			return err
		}
		if matchingMove != nil {
			matchingMove, err = executor.readPublicationMatchingMove(ctx, attempt, input, guard)
			if err != nil || matchingMove == nil {
				return errors.Join(err, persistence.ErrPublicationAdmissionConflict)
			}
		}
	}
	return executor.executeSimplePublication(ctx, attempt, input, guard, outputPath, root, commands, authorizedObservedSourceRepublishTarget, matchingMove, retryMatchingMove)
}

func joinPublicationUnwindError(resultErr, unwindErr error) error {
	return requireSafePublicationUnwind(errors.Join(resultErr, unwindErr), unwindErr)
}

func requireSafePublicationUnwind(resultErr, unwindErr error) error {
	if unwindErr != nil && filedecision.KindOf(resultErr) == filedecision.RefusedBeforeMutation {
		// Native refusal alone does not establish a safe terminal unwind.
		return filedecision.WithKind(resultErr, filedecision.RecoveryRequired)
	}
	return resultErr
}

func (executor *PublicationExecutor) readPublicationMatchingMove(ctx context.Context, attempt *persistence.TrackPublicationAttempt,
	input persistence.PublicationInputs, guard persistence.PublicationDeliveryGuard,
) (*persistence.MatchingRecheckPublicationMoveInput, error) {
	if reader, ok := executor.repository.(interface {
		ReadMatchingRecheckPublicationMoveInput(context.Context, persistence.PublicationDeliveryGuard) (*persistence.MatchingRecheckPublicationMoveInput, error)
	}); ok && input.Audio != nil && attempt.ExpectedGeneration == nil {
		return reader.ReadMatchingRecheckPublicationMoveInput(ctx, guard)
	}
	return nil, nil
}

func (executor *PublicationExecutor) recoverOrdinaryPublication(ctx context.Context, attempt *persistence.TrackPublicationAttempt, input persistence.PublicationInputs,
	guard persistence.PublicationDeliveryGuard, outputPath string, root sourcefs.OutputDirectory, commands *simplePublicationTrackingRunner,
	matchingMove *persistence.MatchingRecheckPublicationMoveInput, claim persistence.PublicationDeliveryClaimOutcome, retryMatchingMove, retryAudioUpgrade bool,
	authorizedObservedSourceRepublishTarget *persistence.PublicationFileIdentity) (bool, error) {
	switch claim {
	case persistence.PublicationDeliverySourceRepublishRecovery:
		recovered, resume, err := executor.recoverInterruptedSourceRepublish(ctx, attempt, input, guard, outputPath, root, commands, authorizedObservedSourceRepublishTarget)
		if err != nil {
			return false, err
		}
		if recovered {
			return false, nil
		}
		if !resume {
			return false, errors.New("source-republish recovery did not authorize preparation")
		}
		if authorizedObservedSourceRepublishTarget.SHA256 == "" {
			attempt.ResumeMode = persistence.PublicationResumeModePrepare
		}
	case persistence.PublicationDeliveryInterrupted:
		recovered, err := executor.recoverInterruptedTagRewrite(ctx, attempt, input, guard, outputPath, root, commands)
		if err != nil {
			return false, err
		}
		if recovered {
			return false, nil
		}
		recovered, err = executor.recoverInterruptedAudioUpgrade(ctx, attempt, input, guard, outputPath, root, commands)
		if err != nil {
			return false, err
		}
		if recovered {
			return false, nil
		}
		recovered, err = executor.recoverInterruptedFirstAudio(ctx, attempt, input, guard, outputPath, root, commands, matchingMove)
		if err != nil {
			return false, err
		}
		if recovered {
			return false, nil
		}
	}
	if retryMatchingMove && claim != persistence.PublicationDeliveryInterrupted {
		recovered, err := executor.recoverInterruptedFirstAudio(ctx, attempt, input, guard, outputPath, root, commands, matchingMove)
		if err != nil || recovered {
			return false, err
		}
	}
	// A quiescent redelivery or a manual retry of an audio upgrade may already
	// have installed its better candidate before the result transaction failed.
	// Inspect and adopt that exact target before rebuilding it from scratch.
	if retryAudioUpgrade && claim != persistence.PublicationDeliveryInterrupted {
		recovered, err := executor.recoverInterruptedAudioUpgrade(ctx, attempt, input, guard, outputPath, root, commands)
		if err != nil || recovered {
			return false, err
		}
	}
	return true, nil
}
