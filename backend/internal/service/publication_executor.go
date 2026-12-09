package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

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
	publicationPinnedToolsRepository
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	ReadPublicationAttempt(context.Context, uuid.UUID) (*persistence.TrackPublicationAttempt, error)
	ClaimPublicationDelivery(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationDeliveryClaimOutcome, error)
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

// GlobalPublicationMutationResource serializes publication execution with
// process-local mutations to publication metadata and the output namespace.
const GlobalPublicationMutationResource = "publication-global-mutation"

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
	var releaseMutation func()
	if !prepare {
		var err error
		releaseMutation, err = executor.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: GlobalPublicationMutationResource, Mode: publication.Exclusive}})
		if err != nil {
			return err
		}
	}
	commands := newSimplePublicationTrackingRunner(executor.commands)
	var releaseResources func()
	defer func() {
		if !commands.QuiescenceUnknown() {
			if releaseResources != nil {
				releaseResources()
			}
			if releaseMutation != nil {
				releaseMutation()
			}
		}
	}()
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
	if err != nil {
		return fmt.Errorf("read publication attempt: %w", err)
	}
	if attempt == nil || attempt.Phase != "queued" && attempt.Phase != "preparing" {
		return errors.New("publication attempt is unavailable")
	}
	if attempt.CurrentFirstScope != nil && !prepare && attempt.PreparedCandidate == nil {
		return errors.New("current first publication installation requires a prepared candidate")
	}
	input, err := persistence.DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return fmt.Errorf("decode frozen publication inputs: %w", err)
	}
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
	}
	defer func() {
		if root != nil {
			resultErr = errors.Join(resultErr, root.Close())
		}
	}()
	guard := persistence.PublicationDeliveryGuard{
		OperationID: operationID, ApplicationAttempt: operation.Attempt,
		RiverJobID: riverJobID, RiverAttempt: riverAttempt,
		ClaimUUID: uuid.New(), BootUUID: executor.bootUUID, DeliveryToken: uuid.NewString(),
		Epoch: attempt.Epoch, CandidateGeneration: attempt.CandidateGeneration, ExpectedPositionID: attempt.PositionID,
	}
	if attempt.CurrentFirstScope != nil {
		planner := persistence.CurrentFirstPublicationPlanner(executor.planCurrentFirstExecution)
		guard.PlanCurrentFirst = &planner
	}
	resources := []publication.ResourceLock{
		{Key: "publication-position:" + attempt.PositionID.String(), Mode: publication.Exclusive},
	}
	if !prepare {
		resources = append(resources, publication.ResourceLock{Key: "publication-output:" + filepath.Clean(outputPath), Mode: publication.Exclusive})
	}
	if input.Audio != nil {
		resources = append(resources, publication.ResourceLock{Key: "source-root:" + input.Audio.RootID.String(), Mode: publication.Shared})
	}
	release, err := executor.coordinator.Acquire(ctx, resources)
	if err != nil {
		return err
	}
	releaseResources = release
	claim, err := executor.repository.ClaimPublicationDelivery(ctx, guard)
	if err != nil || claim != persistence.PublicationDeliveryAcquired && claim != persistence.PublicationDeliveryInterrupted &&
		claim != persistence.PublicationDeliverySourceRepublishRecovery && claim != persistence.PublicationDeliveryReprepare {
		return errors.Join(err, errors.New("publication delivery claim was not acquired"))
	}
	defer func() {
		if commands.QuiescenceUnknown() {
			return
		}
		markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		resultErr = errors.Join(resultErr, executor.repository.MarkPublicationDeliveryReturned(markCtx, guard))
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			resultErr = fmt.Errorf("publication execution panicked: %v", recovered)
		}
	}()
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
		if err != nil || returned {
			return err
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
	var guarded persistence.PublicationInputs
	var live bool
	if input.ManualLyrics != nil {
		guarded, live, err = executor.repository.PublicationManualLyricsPreparationInputs(ctx, guard)
	} else {
		guarded, live, err = executor.repository.PublicationPreparationInputs(ctx, guard)
	}
	if err != nil || !live {
		return errors.Join(errors.New("publication frozen inputs are unavailable for this delivery"), err)
	}
	input = guarded
	if prepare || attempt.PreparedCandidate != nil {
		if prepare {
			return executor.prepareFirstPublicationCandidate(ctx, attempt, input, guard, outputPath, root, commands)
		}
		return executor.installFirstPublicationCandidate(ctx, attempt, input, guard, outputPath, root)
	}
	if input.ProviderTags != nil && input.ProviderTags.Refresh != nil {
		return errors.New("provider-tag refresh requires a prepared publication candidate")
	}
	var matchingMove *persistence.MatchingRecheckPublicationMoveInput
	if reader, ok := executor.repository.(interface {
		ReadMatchingRecheckPublicationMoveInput(context.Context, persistence.PublicationDeliveryGuard) (*persistence.MatchingRecheckPublicationMoveInput, error)
	}); ok && input.Audio != nil && attempt.ExpectedGeneration == nil {
		matchingMove, err = reader.ReadMatchingRecheckPublicationMoveInput(ctx, guard)
		if err != nil {
			return err
		}
	}
	switch claim {
	case persistence.PublicationDeliverySourceRepublishRecovery:
		recovered, resume, err := executor.recoverInterruptedSourceRepublish(ctx, attempt, input, guard, outputPath, root, commands, &authorizedObservedSourceRepublishTarget)
		if err != nil {
			return err
		}
		if recovered {
			return nil
		}
		if !resume {
			return errors.New("source-republish recovery did not authorize preparation")
		}
		if authorizedObservedSourceRepublishTarget.SHA256 == "" {
			attempt.ResumeMode = persistence.PublicationResumeModePrepare
		}
	case persistence.PublicationDeliveryInterrupted:
		recovered, err := executor.recoverInterruptedTagRewrite(ctx, attempt, input, guard, outputPath, root, commands)
		if err != nil {
			return err
		}
		if recovered {
			return nil
		}
		recovered, err = executor.recoverInterruptedAudioUpgrade(ctx, attempt, input, guard, outputPath, root, commands)
		if err != nil {
			return err
		}
		if recovered {
			return nil
		}
		recovered, err = executor.recoverInterruptedFirstAudio(ctx, attempt, input, guard, outputPath, root, commands, matchingMove)
		if err != nil {
			return err
		}
		if recovered {
			return nil
		}
	}
	retryMatchingMove := matchingMove != nil && (claim == persistence.PublicationDeliveryInterrupted ||
		claim == persistence.PublicationDeliveryReprepare || attempt.Phase != "queued" ||
		guard.ApplicationAttempt > 1 || guard.RiverAttempt > 1)
	if retryMatchingMove && claim != persistence.PublicationDeliveryInterrupted {
		recovered, err := executor.recoverInterruptedFirstAudio(ctx, attempt, input, guard, outputPath, root, commands, matchingMove)
		if err != nil || recovered {
			return err
		}
	}
	// A quiescent redelivery or a manual retry of an audio upgrade may already
	// have installed its better candidate before the result transaction failed.
	// Inspect and adopt that exact target before rebuilding it from scratch.
	retryAudioUpgrade := input.AudioUpgrade != nil && (claim == persistence.PublicationDeliveryReprepare ||
		attempt.Phase != "queued" || guard.ApplicationAttempt > 1 || guard.RiverAttempt > 1)
	if retryAudioUpgrade && claim != persistence.PublicationDeliveryInterrupted {
		recovered, err := executor.recoverInterruptedAudioUpgrade(ctx, attempt, input, guard, outputPath, root, commands)
		if err != nil || recovered {
			return err
		}
	}
	allowSourceRepublishReprepare := claim == persistence.PublicationDeliveryReprepare || guard.ApplicationAttempt > 1
	return executor.executeSimplePublication(ctx, attempt, input, guard, outputPath, root, commands, allowSourceRepublishReprepare, authorizedObservedSourceRepublishTarget, matchingMove, retryMatchingMove)
}
