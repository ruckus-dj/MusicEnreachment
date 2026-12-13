package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type ordinaryPublicationInstaller interface {
	InstallOrdinaryPublicationResult(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationInputs, persistence.PublicationResult, bool, func(context.Context) error) (bool, error)
}

// executeSimplePublication builds and verifies a private candidate before the
// short installation transaction. The caller holds the scoped writer keys.
func (executor *PublicationExecutor) executeSimplePublication(
	ctx context.Context,
	attempt *persistence.TrackPublicationAttempt,
	input persistence.PublicationInputs,
	guard persistence.PublicationDeliveryGuard,
	outputRoot string,
	root sourcefs.OutputDirectory,
	commands *simplePublicationTrackingRunner,
	_ bool,
	authorizedObservedSourceRepublishTarget persistence.PublicationFileIdentity,
	matchingMove *persistence.MatchingRecheckPublicationMoveInput,
	retryMatchingMove bool,
) (resultErr error) {
	if input.IntentKind == "rewrite" && (input.Rewrite == nil || input.Audio != nil || input.AudioUpgrade != nil) ||
		input.IntentKind == "audio" && (input.Audio == nil || input.Rewrite != nil) ||
		input.IntentKind != "rewrite" && input.IntentKind != "audio" {
		return errors.New("simple publication input is incomplete")
	}
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validate frozen publication inputs: %w", err)
	}
	stopPrepare := provideractivity.ObserveExecution(ctx, provideractivity.StagePreparingFile)
	defer func() { stopPrepare(resultErr) }()
	manifest, nodes, err := publicationTarget(attempt.NamespaceManifest)
	if err != nil {
		return err
	}
	if input.Rewrite != nil {
		if manifest.RelativePath != input.Rewrite.RelativePath || attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != input.Rewrite.CurrentGeneration {
			return errors.New("publication rewrite target does not match the frozen current generation")
		}
	} else if input.SourceRepublish != nil {
		if input.SourceRepublish.Current.Generation == uuid.Nil || attempt.ExpectedGeneration == nil ||
			*attempt.ExpectedGeneration != input.SourceRepublish.Current.Generation ||
			!input.SourceRepublish.SourceAuthority.Present ||
			input.SourceRepublish.SourceAuthority.PublicationGeneration != input.SourceRepublish.Current.Generation ||
			input.SourceRepublish.SourceAuthority.PublicationEpoch != attempt.Epoch {
			return errors.New("source-republish target does not match known CURRENT authority")
		}
	} else if input.AudioUpgrade != nil {
		expected, err := audioUpgradeTargetRelativePath(input.AudioUpgrade.Current.RelativePath, input.Format, inputAudioFacts(input).AudioSourceFacts())
		if err != nil || manifest.RelativePath != expected || attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != input.AudioUpgrade.Current.Generation {
			return errors.New("audio-upgrade target does not match the frozen current generation")
		}
	} else if manifest.RelativePath == "" || attempt.ExpectedGeneration != nil {
		return errors.New("first publication target does not match the frozen candidate")
	}
	targetParent, err := openPublicationTargetParent(ctx, root, manifest.RelativePath, nodes)
	if err != nil {
		return fmt.Errorf("open publication destination parent: %w", err)
	}
	if targetParent != root {
		defer func() { _ = targetParent.Close() }()
	}
	targetName := path.Base(manifest.RelativePath)
	targetAbsolute := filepath.Join(outputRoot, filepath.FromSlash(manifest.RelativePath))
	if !filepath.IsAbs(targetAbsolute) || filepath.Clean(targetAbsolute) != targetAbsolute {
		return errors.New("publication destination path is invalid")
	}
	mutation, ok := targetParent.(sourcefs.OutputMutation)
	if !ok {
		return errors.New("native publication destination mutation is unavailable")
	}
	durable, _ := executor.repository.(durableOrdinaryPublicationInstaller)
	var work *simplePublicationStaging
	var tempDir string
	if durable != nil {
		work, err = createSimplePublicationStaging(ctx, root, outputRoot, manifest.RelativePath)
		if err != nil {
			return err
		}
		tempDir = work.absolute
	} else {
		tempDir, err = os.MkdirTemp(filepath.Dir(targetAbsolute), ".publication-delivery-")
		if err != nil {
			return fmt.Errorf("create publication candidate directory: %w", err)
		}
	}
	retain := false
	defer func() {
		if work == nil {
			resultErr = deliverydiagnostic.WithCleanup(resultErr, stagingCleanupFailure(
				removeSimplePublicationTempDir(tempDir, commands), deliverydiagnostic.ActionRemoveStaging,
			))
			return
		}
		if !retain && !commands.QuiescenceUnknown() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			resultErr = deliverydiagnostic.WithCleanup(resultErr, stagingCleanupFailure(errors.Join(
				work.prunePreparation(cleanupCtx, ""), work.cleanup(cleanupCtx, targetName, nil),
			), deliverydiagnostic.ActionRemoveStaging))
		}
		resultErr = deliverydiagnostic.WithCleanup(resultErr, stagingCleanupFailure(work.close(), deliverydiagnostic.ActionCloseStaging))
	}()
	inputPath := targetAbsolute
	currentInspectionPath := ""
	audioUpgradeSamePath := input.AudioUpgrade != nil && input.AudioUpgrade.Current.RelativePath == manifest.RelativePath
	if input.Audio != nil {
		inputPath, err = executor.openSimpleAudioSource(ctx, guard, *input.Audio)
		if err != nil {
			return err
		}
		if input.AudioUpgrade != nil {
			if currentAbsolute := filepath.Join(outputRoot, filepath.FromSlash(input.AudioUpgrade.Current.RelativePath)); !filepath.IsAbs(currentAbsolute) || filepath.Clean(currentAbsolute) != currentAbsolute {
				return errors.New("audio-upgrade current path is invalid")
			}
			currentParent, parentErr := openPublicationTargetParent(ctx, root, input.AudioUpgrade.Current.RelativePath, nodes)
			if parentErr != nil {
				return fmt.Errorf("open current audio-upgrade parent: %w", parentErr)
			}
			if currentParent != root {
				defer func() { _ = currentParent.Close() }()
			}
			currentMutation, ok := currentParent.(sourcefs.OutputMutation)
			if !ok {
				return errors.New("native current publication inspection is unavailable")
			}
			currentFile, openErr := currentMutation.OpenExistingRegular(ctx, path.Base(input.AudioUpgrade.Current.RelativePath))
			if openErr != nil {
				return fmt.Errorf("open current audio-upgrade publication: %w", openErr)
			}
			// Copy through the verified handle: the preparation reader must never
			// reopen the live CURRENT path after the identity check.
			inspectionDir, dirErr := os.MkdirTemp(tempDir, ".current-inspection-")
			if dirErr != nil {
				return errors.Join(dirErr, currentFile.Close())
			}
			currentInspectionPath = filepath.Join(inspectionDir, "current"+path.Ext(input.AudioUpgrade.Current.RelativePath))
			copyErr := copyFrozenAudioUpgradeInspection(ctx, currentFile, input.AudioUpgrade.Current.Ownership, currentInspectionPath)
			closeErr := currentFile.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return err
			}
		}
	} else {
		currentFile, openErr := mutation.OpenExistingRegular(ctx, targetName)
		if openErr != nil {
			return fmt.Errorf("open current publication rewrite input: %w", openErr)
		}
		if attempt.ManualRewriteStart != nil {
			inspectionDir, err := os.MkdirTemp(tempDir, ".current-inspection-")
			if err != nil {
				return errors.Join(err, currentFile.Close())
			}
			inputPath = filepath.Join(inspectionDir, "current"+filepath.Ext(targetName))
			copyErr := copyFrozenAudioUpgradeInspection(ctx, currentFile, input.Rewrite.Ownership, inputPath)
			if err := errors.Join(copyErr, currentFile.Close()); err != nil {
				return fmt.Errorf("snapshot owned CURRENT for manual rewrite: %w", err)
			}
		} else if err := currentFile.Close(); err != nil {
			return err
		}
	}
	tempName := filepath.Base(targetAbsolute)
	candidatePath := filepath.Join(tempDir, tempName)
	preparation, err := executor.simplePublicationPreparation(ctx, attempt, input, guard, commands)
	if err != nil {
		return err
	}
	if input.Audio != nil {
		privateInputPath := filepath.Join(tempDir, simplePublicationPrivateInputName)
		if err := copyHeldPublicationSource(ctx, input.Audio, privateInputPath); err != nil {
			return err
		}
		inputPath = privateInputPath
	}
	var prepared PublicationSimplePreparationResult
	prepare := func(ctx context.Context) error {
		if input.SourceRepublish != nil {
			prepared, err = preparation.PrepareSourceRepublish(ctx, input, inputPath, tempDir, candidatePath)
		} else if input.ProviderTags != nil {
			prepared, err = preparation.PrepareProviderTags(ctx, input, targetAbsolute, tempDir, candidatePath)
		} else if input.AudioUpgrade != nil {
			prepared, err = preparation.PrepareAudioUpgrade(ctx, input, inputPath, currentInspectionPath, tempDir, candidatePath)
		} else {
			prepared, err = preparation.Prepare(ctx, input, inputPath, tempDir, candidatePath)
		}
		return err
	}
	if work != nil {
		err = work.withLease(ctx, prepare)
	} else {
		err = prepare(ctx)
	}
	if err != nil {
		return err
	}
	if commands.QuiescenceUnknown() {
		return errors.New("publication command quiescence is unknown")
	}
	observation := prepared.Observation
	observation.RelativePath = manifest.RelativePath
	if matchingMove != nil {
		if err := matchingMove.ValidateQuality(observation); err != nil {
			return err
		}
	}
	if err := executor.checkSimplePublicationCurrent(ctx, guard, input); err != nil {
		return err
	}
	if commands.QuiescenceUnknown() {
		return errors.New("publication command quiescence is unknown")
	}
	var candidateRoot sourcefs.OutputDirectory
	if work != nil {
		candidateRoot = work.dir
	} else {
		candidateRoot, err = sourcefs.NewOutputOpener().OpenRoot(ctx, tempDir)
		if err != nil {
			return fmt.Errorf("open publication candidate directory: %w", err)
		}
		defer func() { _ = candidateRoot.Close() }()
	}
	var candidateInfo fs.FileInfo
	var digest string
	var stagedFile sourcefs.StagedFileWitness
	if work != nil {
		candidateInfo, digest, stagedFile, err = observeSimplePublicationCandidate(ctx, candidateRoot, tempName)
	} else {
		candidateInfo, digest, err = observePublicationCandidate(ctx, candidateRoot, tempName, true)
	}
	if err != nil {
		return fmt.Errorf("verify validated publication candidate: %w", err)
	}
	if digest != observation.PayloadSHA256 {
		return errors.New("publication candidate does not match the validated payload")
	}
	size, mtime := candidateInfo.Size(), fileversion.NormalizeMTime(candidateInfo.ModTime()).UnixMicro()
	identity := persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: digest}
	if !matchesOrdinaryPublicationVersion(candidateInfo, persistence.PublicationFileIdentity{
		SizeBytes: observation.Ownership.ExpectedSize, MTime: observation.Ownership.ExpectedMTime,
	}) {
		return errors.New("publication candidate does not match the validated file version")
	}
	if work != nil {
		if err := work.prunePreparation(ctx, tempName); err != nil {
			return err
		}
		if err := work.syncCandidate(ctx, tempName, candidateInfo); err != nil {
			return err
		}
	} else {
		syncer, ok := candidateRoot.(sourcefs.OutputRegularFileSync)
		if !ok {
			return errors.New("native publication candidate sync is unavailable")
		}
		if err := syncer.SyncExistingRegular(ctx, tempName, candidateInfo); err != nil {
			return fmt.Errorf("sync validated publication candidate: %w", err)
		}
		if err := syncPublicationDirectories(ctx, candidateRoot, targetParent); err != nil {
			return err
		}
	}
	stopPrepare(nil)
	stopInstall := provideractivity.ObserveExecution(ctx, provideractivity.StageInstallingFile)
	defer func() { stopInstall(resultErr) }()
	var obsoleteOutput *persistence.ObsoletePublicationOutputCleanupAdmission
	var obsoleteOutputAbsent *persistence.PublicationObsoleteOutputAbsent
	if attempt.ExpectedGeneration != nil {
		previous, err := executor.repository.ReadPublicationObsoleteOutputCandidate(ctx, guard, manifest.RelativePath)
		if err != nil {
			return fmt.Errorf("read superseded publication output: %w", err)
		}
		if previous != nil {
			if input.SourceRepublish != nil {
				obsoleteOutput, obsoleteOutputAbsent, err = captureSourceRepublishObsoleteOutput(ctx, root, outputRoot, previous.Publication, previous.NamespaceClaimID)
			} else {
				obsoleteOutput, err = captureObsoletePublicationOutput(ctx, root, outputRoot, previous.Publication, previous.NamespaceClaimID)
			}
			if err != nil {
				return fmt.Errorf("capture superseded publication output: %w", err)
			}
		}
	}
	var currentInfo fs.FileInfo
	var currentReplacer sourcefs.OutputAtomicReplace
	currentFile, currentErr := mutation.OpenExistingRegular(ctx, targetName)
	if currentErr == nil {
		currentInfo, err = verifySimplePublicationReplacement(ctx, input, manifest.RelativePath,
			currentFile, authorizedObservedSourceRepublishTarget, matchingMove)
		if err := errors.Join(err, currentFile.Close()); err != nil {
			return err
		}
		// Record no candidate or permit for a replacement whose two versions tie.
		if err := requireDistinctSimplePublicationVersions(currentInfo, identity); err != nil {
			return err
		}
		currentReplacer, ok = targetParent.(sourcefs.OutputAtomicReplace)
		if !ok {
			return errors.New("native atomic publication replacement is unavailable")
		}
	} else if !errors.Is(currentErr, fs.ErrNotExist) {
		return fmt.Errorf("inspect current publication destination: %w", currentErr)
	} else if input.Rewrite != nil || audioUpgradeSamePath || matchingMove != nil && matchingMove.SamePath && !retryMatchingMove ||
		authorizedObservedSourceRepublishTarget.SHA256 != "" {
		return fmt.Errorf("publication destination disappeared before replacement: %w", persistence.ErrPublicationAdmissionConflict)
	}
	var oldParent sourcefs.OutputDirectory
	var oldChain []recoveryDirectory
	var oldName string
	var oldInfo fs.FileInfo
	if input.AudioUpgrade != nil && !audioUpgradeSamePath {
		oldPath := input.AudioUpgrade.Current.RelativePath
		oldName = path.Base(oldPath)
		oldParent, oldChain, err = openExistingPublicationParent(ctx, root, oldPath)
		if err != nil {
			return err
		}
		defer closeOutputChain(oldChain)
		oldMutation, ok := oldParent.(sourcefs.OutputMutation)
		if !ok {
			return sourcefs.ErrUnsupported
		}
		oldInfo, err = reopenFrozenAudioUpgradePredecessor(ctx, oldMutation, oldName, input.AudioUpgrade.Current.Ownership)
		if err != nil {
			return err
		}
	}
	liveParent, chain, err := openExistingPublicationParent(ctx, root, manifest.RelativePath)
	if err != nil {
		return err
	}
	defer closeOutputChain(chain)
	pinnedIdentity, err := targetParent.Identity(ctx)
	if err != nil {
		return err
	}
	liveIdentity, err := liveParent.Identity(ctx)
	if err != nil || liveIdentity != pinnedIdentity {
		return errors.Join(err, errors.New("publication destination parent changed before installation"))
	}
	result := persistence.PublicationResult{
		Observation:                   observation,
		PreservedAudioSHA256:          prepared.PreservedAudioSHA256,
		InitialLyrics:                 prepared.InitialLyrics,
		SourceRepublishOptionalResult: prepared.SourceRepublishOptionalResult,
		ObsoleteOutputCleanup:         obsoleteOutput,
		ObsoleteOutputAbsent:          obsoleteOutputAbsent,
		InstalledOwnership: persistence.PublicationCurrentOwnership{
			Version:  persistence.PublicationCurrentOwnershipVersion,
			Identity: identity,
		},
	}
	if prepared.CoverEmbedding != nil {
		prepared.CoverEmbedding.Generation = guard.CandidateGeneration
		result.CoverEmbedding = prepared.CoverEmbedding
	}
	clearMatchingCandidate, err := executor.recordSimplePublicationCandidate(ctx, attempt, guard, input, identity, manifest.RelativePath, matchingMove)
	if err != nil {
		return err
	}
	if attempt.ExecutionStart != nil {
		recorder, ok := executor.repository.(interface {
			RecordCurrentPublicationNativeResult(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationInputs, persistence.PublicationResult) error
		})
		if !ok {
			return errors.New("publication candidate result recorder is unavailable")
		}
		if err := recorder.RecordCurrentPublicationNativeResult(ctx, guard, input, result); err != nil {
			return err
		}
	}
	if err := syncPublicationPinnedAncestors(ctx, chain); err != nil {
		return err
	}
	noReplaceCollision := false
	installNative := func(nativeCtx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := verifyPublicationParentChain(nativeCtx, root, chain); err != nil {
			return err
		}
		verifyStaging := candidateRoot.Verify
		if work != nil {
			verifyStaging = work.verify
		}
		if err := verifyStaging(nativeCtx); err != nil {
			return err
		}
		if err := verifyPublicationCandidateMeasurement(nativeCtx, candidateRoot, tempName, candidateInfo); err != nil {
			return err
		}
		if oldInfo != nil {
			if err := verifyPublicationParentChain(nativeCtx, root, oldChain); err != nil {
				return err
			}
			if err := verifyPublicationCandidateMeasurement(nativeCtx, oldParent, oldName, oldInfo); err != nil {
				return err
			}
		}
		if currentReplacer != nil {
			if err := currentReplacer.AtomicReplaceExisting(nativeCtx, candidateRoot, tempName, candidateInfo, targetName, currentInfo); err != nil {
				return fmt.Errorf("atomically replace current publication: %w", err)
			}
		} else if err := mutation.RenameNoReplace(nativeCtx, candidateRoot, tempName, targetParent, targetName); err != nil {
			noReplaceCollision = errors.Is(err, fs.ErrExist)
			return fmt.Errorf("install publication without replacement: %w", err)
		}
		if err := verifyInstalledSimplePublicationVersion(nativeCtx, targetParent, targetName, candidateInfo, identity); err != nil {
			if durable != nil {
				err = errors.Join(persistence.ErrOrdinaryPublicationInstallPending, err)
			}
			return err
		}
		if err := syncPublicationChangedDirectories(nativeCtx, candidateRoot, chain); err != nil {
			return err
		}
		return verifyPublicationParentChain(nativeCtx, root, chain)
	}
	if durable != nil {
		var previousPath string
		if obsoleteOutput != nil {
			previousPath = obsoleteOutput.RelativePath
		}
		if matchingMove != nil && !matchingMove.SamePath {
			previousPath = matchingMove.Current.RelativePath
		}
		receipt, err := makeOrdinaryInstallReceipt(ctx, work, result, stagedFile, currentInfo, previousPath,
			authorizedObservedSourceRepublishTarget.SHA256 != "")
		if err != nil {
			return err
		}
		// Even a failed response may follow a committed permit.
		retain = true
		admitted, err := durable.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
		if err != nil {
			retain = !errors.Is(err, persistence.ErrOrdinaryPublicationInstallNotAdmitted)
			return err
		}
		guard.OrdinaryInstallLeaseToken = admitted.Token
		if err := installNative(ctx); err != nil {
			if noReplaceCollision {
				collisionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				abortErr := durable.AbortUnstartedOrdinaryPublicationInstall(collisionCtx, guard, admitted.Token)
				retain = abortErr != nil
				return errors.Join(err, abortErr)
			}
			return err
		}
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		settled, err := durable.FinishOrdinaryPublicationInstall(finishCtx, guard, admitted.Token)
		if err != nil || !settled {
			return errors.Join(err, errors.New("publication result was not committed"))
		}
		retain = false
		return nil
	}
	installer, ok := executor.repository.(ordinaryPublicationInstaller)
	if !ok {
		return errors.New("guarded ordinary publication installation is unavailable")
	}
	committed, err := installer.InstallOrdinaryPublicationResult(context.WithoutCancel(ctx), guard, input, result,
		authorizedObservedSourceRepublishTarget.SHA256 != "", installNative)
	if noReplaceCollision {
		recoveryCtx := context.WithoutCancel(ctx)
		if clearMatchingCandidate != nil {
			err = errors.Join(err, clearMatchingCandidate(recoveryCtx))
		}
		if attempt.ExecutionStart != nil || input.SourceRepublish != nil && input.SourceRepublish.OutputRoot != "" {
			if recorder, ok := executor.repository.(interface {
				DiscardOrdinaryPublicationCollision(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationResult) error
			}); ok {
				err = errors.Join(err, recorder.DiscardOrdinaryPublicationCollision(recoveryCtx, guard, result))
			}
		}
	}
	if err != nil || !committed {
		return errors.Join(err, errors.New("publication result was not committed"))
	}
	return nil
}

func requireDistinctSimplePublicationVersions(current fs.FileInfo, candidate persistence.PublicationFileIdentity) error {
	if matchesOrdinaryPublicationVersion(current, candidate) {
		return ordinaryInstallVersionFailure(fmt.Errorf("publication destination and candidate have the same file version: %w",
			persistence.ErrPublicationAdmissionConflict))
	}
	return nil
}

func verifyInstalledSimplePublicationVersion(ctx context.Context, parent sourcefs.OutputDirectory, name string,
	candidate fs.FileInfo, expected persistence.PublicationFileIdentity,
) error {
	// The receipt stores the staged measurement. Settlement can use it only
	// after confirming that the actual destination has the same stored version.
	installed, _, err := observePublicationCandidate(ctx, parent, name, false)
	if err != nil || !matchesOrdinaryPublicationVersion(installed, expected) || !os.SameFile(candidate, installed) {
		return ordinaryInstallVersionFailure(fmt.Errorf("installed publication does not match the saved candidate version: %w",
			persistence.ErrPublicationAdmissionConflict))
	}
	return nil
}

func ordinaryInstallVersionFailure(err error) error {
	return deliverydiagnostic.WithFacts(err, deliverydiagnostic.Facts{
		Action: deliverydiagnostic.ActionInstallFile, Stage: deliverydiagnostic.StageInstallingFile,
		Role: deliverydiagnostic.RoleInstalledOutput,
	})
}

func verifySimplePublicationReplacement(
	ctx context.Context, input persistence.PublicationInputs, relativePath string, file sourcefs.RegularFile,
	observedSourceRepublish persistence.PublicationFileIdentity,
	move *persistence.MatchingRecheckPublicationMoveInput,
) (fs.FileInfo, error) {
	before, err := file.Stat(ctx)
	if err != nil {
		return nil, err
	}
	var expected persistence.PublicationFileIdentity
	switch {
	case move != nil && move.SamePath && move.Current.RelativePath == relativePath:
		expected = move.Current.Ownership
	case input.Rewrite != nil:
		expected = input.Rewrite.Ownership
	case input.AudioUpgrade != nil && input.AudioUpgrade.Current.RelativePath == relativePath:
		expected = input.AudioUpgrade.Current.Ownership
	case input.SourceRepublish != nil && observedSourceRepublish.SHA256 != "":
		expected = observedSourceRepublish
	case input.SourceRepublish != nil && input.SourceRepublish.Current.RelativePath == relativePath:
		expected = input.SourceRepublish.Current.Ownership
	default:
		return nil, fmt.Errorf("publication destination is occupied: %w", persistence.ErrPublicationAdmissionConflict)
	}
	if !before.Mode().IsRegular() || expected.SizeBytes == nil && expected.MTime == nil && expected.SHA256 == "" {
		return nil, persistence.ErrPublicationAdmissionConflict
	}
	matches := (expected.SizeBytes == nil || before.Size() == *expected.SizeBytes) &&
		(expected.MTime == nil || fileversion.SameMTime(before.ModTime(), time.UnixMicro(*expected.MTime)))
	if matches && expected.SHA256 != "" {
		digest, err := digestRegular(ctx, file)
		if err != nil {
			return nil, err
		}
		matches = digest == expected.SHA256
	}
	after, err := file.Stat(ctx)
	if err != nil || !samePublicationCandidateMeasurement(before, after) {
		return nil, errors.Join(err, persistence.ErrPublicationAdmissionConflict)
	}
	if matches {
		return after, nil
	}
	return nil, fmt.Errorf("publication destination does not match the owned file: %w", persistence.ErrPublicationAdmissionConflict)
}

func (executor *PublicationExecutor) recordSimplePublicationCandidate(
	ctx context.Context, attempt *persistence.TrackPublicationAttempt, guard persistence.PublicationDeliveryGuard,
	input persistence.PublicationInputs, identity persistence.PublicationFileIdentity, relativePath string,
	move *persistence.MatchingRecheckPublicationMoveInput,
) (clearMatchingCandidate func(context.Context) error, err error) {
	if attempt.ManualRewriteStart != nil {
		recorder, ok := executor.repository.(interface {
			RecordCurrentManualRewriteCandidate(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationFileIdentity) error
		})
		if !ok {
			return nil, errors.New("manual rewrite candidate recorder is unavailable")
		}
		return nil, recorder.RecordCurrentManualRewriteCandidate(ctx, guard, identity)
	}
	if input.SourceRepublish != nil && input.SourceRepublish.OutputRoot != "" {
		recorder, ok := executor.repository.(interface {
			RecordCurrentSourceRepublishCandidate(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationFileIdentity) error
		})
		if !ok {
			return nil, errors.New("source republish candidate recorder is unavailable")
		}
		return nil, recorder.RecordCurrentSourceRepublishCandidate(ctx, guard, identity)
	}
	if move != nil && attempt.ExecutionStart == nil {
		recorder, ok := executor.repository.(interface {
			RecordMatchingRecheckMoveCandidate(context.Context, persistence.PublicationDeliveryGuard, string, string) error
		})
		if !ok {
			return nil, errors.New("matching move candidate recorder is unavailable")
		}
		if err := recorder.RecordMatchingRecheckMoveCandidate(ctx, guard, relativePath, identity.SHA256); err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			return recorder.RecordMatchingRecheckMoveCandidate(ctx, guard, relativePath, "")
		}, nil
	}
	return nil, nil
}

type simpleManualLyricsValidator struct {
	validator PublicationStageValidator
}

func (validator simpleManualLyricsValidator) Validate(ctx context.Context, filename string, input persistence.PublicationInputs) (PublicationStageObservation, error) {
	// The manual authority payload is not executable metadata. Audio/tag validation
	// checks only the exact desired tags; DB authority is not a tag-reader concern.
	input.ManualLyrics = nil
	return validator.validator.Validate(ctx, filename, input)
}

func (executor *PublicationExecutor) openSimpleAudioSource(ctx context.Context, guard persistence.PublicationDeliveryGuard, input persistence.PublicationAudioInput) (string, error) {
	holdID, found, err := executor.repository.PublicationSourceHoldForDelivery(ctx, guard)
	if err != nil || !found {
		return "", errors.Join(err, errors.New("publication source hold is unavailable"))
	}
	hold, valid, err := executor.repository.CheckPublicationSourceHoldForDelivery(ctx, guard, holdID)
	if err != nil || !valid || hold.SourceRootID != input.RootID || hold.SourceLocationID != input.LocationID ||
		hold.WorkID != input.WorkID || hold.MediaVariantID != input.MediaVariantID ||
		hold.ConfiguredPath != input.ConfiguredRootPath || hold.InventoryPath != input.InventoryRootPath ||
		hold.RelativePath != input.RelativePath || !fileversion.Same(hold.SizeBytes, hold.Mtime, input.SizeBytes, input.MTime) {
		return "", errors.Join(err, errors.New("publication source hold does not match frozen audio input"))
	}
	inputPath, err := resolveSimpleAudioSourcePath(ctx, hold.ConfiguredPath, hold.RelativePath, hold.SizeBytes, hold.Mtime)
	if err != nil {
		return "", err
	}
	return inputPath, nil
}

var errHeldPublicationSourceStamp = errors.New("held publication source changed before preparation")

func resolveSimpleAudioSourcePath(ctx context.Context, rootPath, relativePath string, size int64, mtime time.Time) (string, error) {
	root, err := sourcefs.NewOpener().OpenRoot(ctx, rootPath)
	if err != nil {
		return "", fmt.Errorf("open held publication source root: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := sourcefs.OpenRegularAt(ctx, root, relativePath)
	if err != nil {
		return "", fmt.Errorf("open held publication source: %w", err)
	}
	info, statErr := file.Stat(ctx)
	closeErr := file.Close()
	if err := errors.Join(statErr, closeErr); err != nil {
		return "", fmt.Errorf("inspect held publication source: %w", err)
	}
	if !info.Mode().IsRegular() || !fileversion.Same(info.Size(), info.ModTime(), size, mtime) {
		return "", errHeldPublicationSourceStamp
	}
	return filepath.Join(rootPath, filepath.FromSlash(relativePath)), nil
}

// simplePublicationPrivateInputName is a fixed, extensionless private copy name.
// A valid source basename can already use the filesystem's whole per-component
// budget, so prefixing it would overflow; ffmpeg receives an explicit demuxer
// and metadata capture sniffs content, so no extension is required.
const simplePublicationPrivateInputName = "source-input"

// copyHeldPublicationSource copies only bytes whose opened-file size and mtime
// still match the frozen inventory facts. The copy is made after tool resolution
// so a source changed since the earlier hold check can never reach a transformer.
func copyHeldPublicationSource(ctx context.Context, input *persistence.PublicationAudioInput, destination string) (resultErr error) {
	root, err := sourcefs.NewOpener().OpenRoot(ctx, input.ConfiguredRootPath)
	if err != nil {
		return fmt.Errorf("open held publication source root for private copy: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	source, err := sourcefs.OpenRegularAt(ctx, root, input.RelativePath)
	if err != nil {
		return fmt.Errorf("open held publication source for private copy: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, source.Close()) }()
	validate := func() error {
		info, err := source.Stat(ctx)
		if err != nil {
			return fmt.Errorf("inspect held publication source for private copy: %w", err)
		}
		if !info.Mode().IsRegular() || !fileversion.Same(info.Size(), info.ModTime(), input.SizeBytes, input.MTime) {
			return errors.New("held publication source changed before or during private copy")
		}
		return nil
	}
	if err := validate(); err != nil {
		return err
	}
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create private publication source copy: %w", err)
	}
	copyErr := source.Borrow(ctx, func(file *os.File) error {
		reader := inspectionContextReader{ctx: ctx, reader: file}
		written, err := io.Copy(output, io.LimitReader(reader, input.SizeBytes))
		if err == nil && written != input.SizeBytes {
			return io.ErrUnexpectedEOF
		}
		return err
	})
	if copyErr == nil {
		copyErr = validate()
	}
	var syncErr error
	if copyErr == nil {
		syncErr = output.Sync()
	}
	closeErr := output.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		_ = os.Remove(destination)
		return fmt.Errorf("copy held publication source to private input: %w", err)
	}
	return nil
}

func (executor *PublicationExecutor) checkSimplePublicationCurrent(ctx context.Context, guard persistence.PublicationDeliveryGuard, input persistence.PublicationInputs) error {
	var current persistence.PublicationInputs
	var valid bool
	var err error
	if input.ManualLyrics != nil {
		current, valid, err = executor.repository.PublicationManualLyricsPreparationInputs(ctx, guard)
	} else {
		current, valid, err = executor.repository.PublicationPreparationInputs(ctx, guard)
	}
	if err != nil || !valid || !sameSimplePublicationInputs(current, input) {
		return errors.Join(err, errors.New("publication inputs or current generation changed before installation"))
	}
	return nil
}

func sameSimplePublicationInputs(current, frozen persistence.PublicationInputs) bool {
	// Reuse the strict frozen-input representation comparison without depending on
	// incidental struct pointer identity.
	left, errLeft := json.Marshal(current)
	right, errRight := json.Marshal(frozen)
	return errLeft == nil && errRight == nil && string(left) == string(right)
}

type simplePublicationTrackingRunner struct {
	runner  PublicationCommandRunner
	mu      sync.Mutex
	unknown bool
}

func newSimplePublicationTrackingRunner(runner PublicationCommandRunner) *simplePublicationTrackingRunner {
	return &simplePublicationTrackingRunner{runner: runner}
}

func (runner *simplePublicationTrackingRunner) record(result PublicationCommandResult) {
	if result.QuiescenceEstablished {
		return
	}
	runner.mu.Lock()
	runner.unknown = true
	runner.mu.Unlock()
}

func (runner *simplePublicationTrackingRunner) recordUnknown() {
	runner.mu.Lock()
	runner.unknown = true
	runner.mu.Unlock()
}

func (runner *simplePublicationTrackingRunner) QuiescenceUnknown() bool {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return runner.unknown
}

func removeSimplePublicationTempDir(tempDir string, runner *simplePublicationTrackingRunner) error {
	if runner.QuiescenceUnknown() {
		return nil
	}
	return os.RemoveAll(tempDir)
}

func (runner *simplePublicationTrackingRunner) Run(ctx context.Context, name string, args ...string) (PublicationCommandResult, error) {
	if runner.QuiescenceUnknown() {
		return PublicationCommandResult{}, errors.New("publication command quiescence is unknown")
	}
	completed := false
	defer func() {
		if !completed {
			runner.recordUnknown()
		}
	}()
	result, err := runner.runner.Run(ctx, name, args...)
	completed = true
	runner.record(result)
	if !result.QuiescenceEstablished {
		err = errors.Join(err, errors.New("publication command quiescence is unknown"))
	}
	return result, err
}

type simplePublicationFileTrackingRunner struct {
	*simplePublicationTrackingRunner
}

func (runner simplePublicationFileTrackingRunner) RunFile(ctx context.Context, request tools.FileCommandRequest) (PublicationCommandResult, error) {
	if runner.QuiescenceUnknown() {
		return PublicationCommandResult{}, errors.New("publication command quiescence is unknown")
	}
	fileRunner, ok := runner.runner.(PublicationFileCommandRunner)
	if !ok {
		return unavailablePublicationCommand()
	}
	completed := false
	defer func() {
		if !completed {
			runner.recordUnknown()
		}
	}()
	result, err := fileRunner.RunFile(ctx, request)
	completed = true
	runner.record(result)
	if !result.QuiescenceEstablished {
		err = errors.Join(err, errors.New("publication command quiescence is unknown"))
	}
	return result, err
}

func (runner *simplePublicationTrackingRunner) PublicationCommandRunner() PublicationCommandRunner {
	if _, ok := runner.runner.(PublicationFileCommandRunner); ok {
		return simplePublicationFileTrackingRunner{runner}
	}
	return runner
}

type simplePublicationToolCommands struct{ runner PublicationCommandRunner }

func (commands simplePublicationToolCommands) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	result, err := commands.runner.Run(ctx, name, args...)
	return result.Output, err
}

var _ PublicationCommandRunner = (*simplePublicationTrackingRunner)(nil)
var _ PublicationFileCommandRunner = simplePublicationFileTrackingRunner{}

func publicationTarget(raw []byte) (persistence.PublicationNamespaceNode, []persistence.PublicationNamespaceNode, error) {
	var manifest struct {
		Version int                                    `json:"version"`
		Nodes   []persistence.PublicationNamespaceNode `json:"nodes"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || manifest.Version != 1 || len(manifest.Nodes) == 0 || decoder.Decode(new(any)) != io.EOF {
		return persistence.PublicationNamespaceNode{}, nil, errors.New("publication namespace manifest is invalid")
	}
	var target *persistence.PublicationNamespaceNode
	for i := range manifest.Nodes {
		if manifest.Nodes[i].NodeKind == "file" {
			if target != nil {
				return persistence.PublicationNamespaceNode{}, nil, errors.New("publication namespace has multiple file targets")
			}
			target = &manifest.Nodes[i]
		}
	}
	if target == nil || target.RelativePath == "" || target.CanonicalKey == "" {
		return persistence.PublicationNamespaceNode{}, nil, errors.New("publication namespace has no file target")
	}
	return *target, manifest.Nodes, nil
}

func audioUpgradeTargetRelativePath(currentRelative string, format publication.AudioPublicationFormat, source publication.AudioSourceFacts) (string, error) {
	if currentRelative == "" || path.IsAbs(currentRelative) || path.Clean(currentRelative) != currentRelative || strings.ContainsAny(currentRelative, "\\:\x00") {
		return "", errors.New("audio-upgrade current relative path is invalid")
	}
	for _, component := range strings.Split(currentRelative, "/") {
		if component == "" || component == "." || component == ".." {
			return "", errors.New("audio-upgrade current relative path is invalid")
		}
	}
	plan, err := publication.PlanAudioTransform(format, source)
	if err != nil {
		return "", fmt.Errorf("plan audio-upgrade target: %w", err)
	}
	if plan.Extension == "" || strings.ContainsAny(plan.Extension, "/\\:\x00") || plan.Extension == "." || plan.Extension == ".." {
		return "", errors.New("audio-upgrade target extension is invalid")
	}
	return strings.TrimSuffix(currentRelative, path.Ext(currentRelative)) + "." + plan.Extension, nil
}

// copyFrozenAudioUpgradeInspection copies CURRENT through the already-opened,
// no-follow handle. Size, modification time and digest must match the frozen
// witness, and the source must not change during the copy; the private snapshot
// is the only CURRENT bytes the preparation reader sees.
func copyFrozenAudioUpgradeInspection(ctx context.Context, file sourcefs.RegularFile, ownership persistence.PublicationFileIdentity, destination string) (resultErr error) {
	if file == nil || ownership.SizeBytes == nil || *ownership.SizeBytes < 0 || ownership.MTime == nil || len(ownership.SHA256) != 2*sha256.Size {
		return errors.New("current audio-upgrade publication witness is incomplete")
	}
	before, err := file.Stat(ctx)
	if err != nil {
		return fmt.Errorf("inspect current audio-upgrade publication: %w", err)
	}
	if !matchesOrdinaryPublicationVersion(before, ownership) {
		return errors.New("current audio-upgrade publication changed before inspection copy")
	}
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create current audio-upgrade inspection copy: %w", err)
	}
	hash := sha256.New()
	copyErr := file.Borrow(ctx, func(native *os.File) error {
		written, err := io.CopyN(io.MultiWriter(output, hash), inspectionContextReader{ctx: ctx, reader: native}, before.Size())
		if err != nil {
			return err
		}
		if written != before.Size() {
			return io.ErrUnexpectedEOF
		}
		var extra [1]byte
		n, err := native.Read(extra[:])
		if n != 0 {
			return errors.New("current audio-upgrade publication grew during inspection copy")
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return ctx.Err()
	})
	after, statErr := file.Stat(ctx)
	if copyErr == nil && statErr == nil {
		switch {
		case !os.SameFile(before, after) || !fileversion.Same(before.Size(), before.ModTime(), after.Size(), after.ModTime()):
			copyErr = errors.New("current audio-upgrade publication changed during inspection copy")
		case hex.EncodeToString(hash.Sum(nil)) != ownership.SHA256:
			copyErr = errors.New("current audio-upgrade publication does not match the frozen witness")
		}
	}
	syncErr := output.Sync()
	closeErr := output.Close()
	if err := errors.Join(copyErr, statErr, syncErr, closeErr); err != nil {
		_ = os.Remove(destination)
		return fmt.Errorf("copy current audio-upgrade publication: %w", err)
	}
	return nil
}

// verifyAudioUpgradePredecessor requires an open CURRENT publication to be the
// exact frozen witness. The digest is read through the handle and the identity
// is re-read afterwards, so a concurrent replacement or rewrite is rejected
// rather than transformed or installed over.
func verifyAudioUpgradePredecessor(ctx context.Context, file sourcefs.RegularFile, before fs.FileInfo, ownership persistence.PublicationFileIdentity) (fs.FileInfo, error) {
	if before == nil || !before.Mode().IsRegular() || ownership.SizeBytes == nil || *ownership.SizeBytes < 0 || ownership.MTime == nil {
		return nil, errors.New("current audio-upgrade publication witness is incomplete")
	}
	if !matchesOrdinaryPublicationVersion(before, ownership) {
		return nil, errors.New("current audio-upgrade publication changed before replacement")
	}
	digest, err := digestRegular(ctx, file)
	if err != nil {
		return nil, fmt.Errorf("hash current audio-upgrade publication: %w", err)
	}
	after, err := file.Stat(ctx)
	if err != nil {
		return nil, fmt.Errorf("inspect current audio-upgrade publication: %w", err)
	}
	if !os.SameFile(before, after) || !fileversion.Same(before.Size(), before.ModTime(), after.Size(), after.ModTime()) || digest != ownership.SHA256 {
		return nil, errors.New("current audio-upgrade publication changed before replacement")
	}
	return after, nil
}

// reopenFrozenAudioUpgradePredecessor reopens the predecessor through the pinned
// parent and verifies the frozen witness again immediately before a namespace
// mutation.
func reopenFrozenAudioUpgradePredecessor(ctx context.Context, mutation sourcefs.OutputMutation, name string, ownership persistence.PublicationFileIdentity) (fs.FileInfo, error) {
	file, err := mutation.OpenExistingRegular(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("reopen current audio-upgrade publication: %w", err)
	}
	info, statErr := file.Stat(ctx)
	if statErr != nil {
		_ = file.Close()
		return nil, fmt.Errorf("inspect current audio-upgrade publication: %w", statErr)
	}
	verified, verifyErr := verifyAudioUpgradePredecessor(ctx, file, info, ownership)
	closeErr := file.Close()
	return verified, errors.Join(verifyErr, closeErr)
}

func digestRegular(ctx context.Context, file sourcefs.RegularFile) (string, error) {
	var sum [sha256.Size]byte
	err := file.Borrow(ctx, func(native *os.File) error {
		hash := sha256.New()
		if _, err := io.Copy(hash, native); err != nil {
			return err
		}
		copy(sum[:], hash.Sum(nil))
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(sum[:]), nil
}
