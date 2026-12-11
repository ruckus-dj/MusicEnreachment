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
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// executeSimplePublication is the journal-free live path for first-audio and
// rewrite deliveries. The candidate is rebuilt beside the destination before
// native installation and the actual installed result is committed directly.
func (executor *PublicationExecutor) executeSimplePublication(
	ctx context.Context,
	attempt *persistence.TrackPublicationAttempt,
	input persistence.PublicationInputs,
	guard persistence.PublicationDeliveryGuard,
	outputRoot string,
	root sourcefs.OutputDirectory,
	commands *simplePublicationTrackingRunner,
	allowSourceRepublishReprepare bool,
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
	tempDir, err := os.MkdirTemp(filepath.Dir(targetAbsolute), ".publication-delivery-")
	if err != nil {
		return fmt.Errorf("create publication candidate directory: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, removeSimplePublicationTempDir(tempDir, commands))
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
	if input.SourceRepublish != nil {
		prepared, err = preparation.PrepareSourceRepublish(ctx, input, inputPath, tempDir, candidatePath)
	} else if input.ProviderTags != nil {
		prepared, err = preparation.PrepareProviderTags(ctx, input, targetAbsolute, tempDir, candidatePath)
	} else if input.AudioUpgrade != nil {
		prepared, err = preparation.PrepareAudioUpgrade(ctx, input, inputPath, currentInspectionPath, tempDir, candidatePath)
	} else {
		prepared, err = preparation.Prepare(ctx, input, inputPath, tempDir, candidatePath)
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
	candidateRoot, err := sourcefs.NewOutputOpener().OpenRoot(ctx, tempDir)
	if err != nil {
		return fmt.Errorf("open publication candidate directory: %w", err)
	}
	defer func() { _ = candidateRoot.Close() }()
	candidateMutation, ok := candidateRoot.(sourcefs.OutputMutation)
	if !ok {
		return errors.New("native publication candidate mutation is unavailable")
	}
	candidateFile, err := candidateMutation.OpenExistingRegular(ctx, tempName)
	if err != nil {
		return fmt.Errorf("open validated publication candidate: %w", err)
	}
	candidateInfo, err := candidateFile.Stat(ctx)
	if err != nil {
		_ = candidateFile.Close()
		return err
	}
	if !candidateInfo.Mode().IsRegular() {
		_ = candidateFile.Close()
		return errors.New("validated publication candidate is not a regular file")
	}
	if err := candidateFile.Close(); err != nil {
		return err
	}
	if matchingMove != nil && matchingMove.SamePath {
		if err := executor.checkSimplePublicationCurrent(ctx, guard, input); err != nil {
			return err
		}
		// The guarded callback owns both positions and rechecks the predecessor
		// claim and cover choice in the same transaction as the native replace.
		return executor.installMatchingRecheckSamePath(ctx, guard, matchingMove.Current, manifest.RelativePath,
			targetParent, mutation, candidateRoot, tempName, candidateInfo, prepared, observation, retryMatchingMove)
	}
	releaseAuthority, err := executor.acquireOrdinaryPublicationAuthority(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if !commands.QuiescenceUnknown() {
			releaseAuthority()
		}
	}()
	if err := executor.checkSimplePublicationCurrent(ctx, guard, input); err != nil {
		return err
	}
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
	recordSourceRepublishCandidate := func() error {
		if input.SourceRepublish == nil || input.SourceRepublish.OutputRoot == "" {
			return nil
		}
		recorder, ok := executor.repository.(interface {
			RecordCurrentSourceRepublishCandidate(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationFileIdentity) error
		})
		if !ok {
			return errors.New("source republish candidate recorder is unavailable")
		}
		size, mtime := candidateInfo.Size(), candidateInfo.ModTime().UnixMicro()
		return recorder.RecordCurrentSourceRepublishCandidate(ctx, guard, persistence.PublicationFileIdentity{
			SizeBytes: &size, MTime: &mtime, SHA256: observation.PayloadSHA256,
		})
	}
	currentFile, currentErr := mutation.OpenExistingRegular(ctx, targetName)
	if currentErr == nil {
		currentInfo, statErr := currentFile.Stat(ctx)
		if statErr != nil {
			_ = currentFile.Close()
			return statErr
		}
		if input.AudioUpgrade != nil {
			if !audioUpgradeSamePath {
				_ = currentFile.Close()
				return errors.Join(persistence.ErrPublicationAdmissionConflict, errors.New("audio-upgrade destination exists at an unexpected different extension"))
			}
			verified, verifyErr := verifyAudioUpgradePredecessor(ctx, currentFile, currentInfo, input.AudioUpgrade.Current.Ownership)
			if verifyErr != nil {
				_ = currentFile.Close()
				return verifyErr
			}
			currentInfo = verified
		}
		if matchingMove != nil {
			return errors.Join(persistence.ErrPublicationAdmissionConflict, currentFile.Close())
		}
		if input.SourceRepublish != nil {
			identity := input.SourceRepublish.Current.Ownership
			currentDigest, digestErr := digestRegular(ctx, currentFile)
			samePathAsCurrent := manifest.RelativePath == input.SourceRepublish.Current.RelativePath
			oldIdentityMatches := samePathAsCurrent && digestErr == nil && identity.SizeBytes != nil && identity.MTime != nil &&
				currentInfo.Mode().IsRegular() && currentInfo.Size() == *identity.SizeBytes &&
				currentInfo.ModTime().UnixMicro() == *identity.MTime && currentDigest == identity.SHA256
			if !oldIdentityMatches || authorizedObservedSourceRepublishTarget.SHA256 != "" {
				if !allowSourceRepublishReprepare && authorizedObservedSourceRepublishTarget.SHA256 == "" {
					_ = currentFile.Close()
					return errors.Join(errors.New("source-republish CURRENT output changed before replacement"), digestErr)
				}
				inspected, inspectErr := executor.inspectSourceRepublishTargetForReprepare(ctx, input, guard, mutation, targetName, currentFile, currentInfo, commands, authorizedObservedSourceRepublishTarget)
				if inspectErr != nil {
					_ = currentFile.Close()
					return inspectErr
				}
				currentInfo = inspected.info
				digestErr = nil
			}
			if digestErr != nil {
				_ = currentFile.Close()
				return fmt.Errorf("inspect source-republish CURRENT output: %w", digestErr)
			}
		}
		if err := currentFile.Close(); err != nil {
			return err
		}
		if err := executor.checkPublicationResultCurrent(ctx, guard); err != nil {
			return err
		}
		replacer, ok := targetParent.(sourcefs.OutputAtomicReplace)
		if !ok {
			return errors.New("native atomic publication replacement is unavailable")
		}
		replaceAllowed, err := executor.repository.CheckPublicationTargetReplacement(ctx, guard, manifest.RelativePath)
		if err != nil {
			return fmt.Errorf("check publication replacement authority: %w", err)
		}
		if !replaceAllowed {
			return persistence.ErrPublicationAdmissionConflict
		}
		if input.AudioUpgrade != nil {
			// Compare CURRENT again immediately before the namespace mutation so a
			// replacement between preparation and installation cannot be adopted.
			verified, verifyErr := reopenFrozenAudioUpgradePredecessor(ctx, mutation, targetName, input.AudioUpgrade.Current.Ownership)
			if verifyErr != nil {
				return verifyErr
			}
			currentInfo = verified
		}
		if attempt.ManualRewriteStart != nil {
			verified, verifyErr := reopenFrozenAudioUpgradePredecessor(ctx, mutation, targetName, input.Rewrite.Ownership)
			if verifyErr != nil {
				return verifyErr
			}
			currentInfo = verified
			recorder, ok := executor.repository.(interface {
				RecordCurrentManualRewriteCandidate(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationFileIdentity) error
			})
			if !ok {
				return errors.New("manual rewrite candidate recorder is unavailable")
			}
			size, mtime := candidateInfo.Size(), candidateInfo.ModTime().UnixMicro()
			if err := recorder.RecordCurrentManualRewriteCandidate(ctx, guard, persistence.PublicationFileIdentity{
				SizeBytes: &size, MTime: &mtime, SHA256: observation.PayloadSHA256,
			}); err != nil {
				return err
			}
		}
		if err := recordSourceRepublishCandidate(); err != nil {
			return err
		}
		if err := replacer.AtomicReplaceExisting(ctx, candidateRoot, tempName, candidateInfo, targetName, currentInfo); err != nil {
			return fmt.Errorf("atomically replace current publication: %w", err)
		}
	} else if errors.Is(currentErr, fs.ErrNotExist) || errors.Is(currentErr, os.ErrNotExist) {
		if attempt.ManualRewriteStart != nil {
			return fmt.Errorf("manual rewrite CURRENT disappeared before replacement: %w", persistence.ErrPublicationAdmissionConflict)
		}
		if audioUpgradeSamePath {
			return fmt.Errorf("audio-upgrade CURRENT disappeared before replacement: %w", persistence.ErrPublicationAdmissionConflict)
		}
		if err := executor.checkPublicationResultCurrent(ctx, guard); err != nil {
			return err
		}
		recorder, ok := executor.repository.(interface {
			RecordMatchingRecheckMoveCandidate(context.Context, persistence.PublicationDeliveryGuard, string, string) error
		})
		if matchingMove != nil {
			if !ok {
				return persistence.ErrPublicationAdmissionConflict
			}
			if err := recorder.RecordMatchingRecheckMoveCandidate(ctx, guard, manifest.RelativePath, observation.PayloadSHA256); err != nil {
				return err
			}
		}
		if input.SourceRepublish != nil {
			replaceAllowed, err := executor.repository.CheckPublicationTargetReplacement(ctx, guard, manifest.RelativePath)
			if err != nil || !replaceAllowed {
				return errors.Join(err, errors.New("source-republish namespace replacement authority is unavailable"))
			}
		}
		var audioUpgradePredecessor fs.FileInfo
		if input.AudioUpgrade != nil && !audioUpgradeSamePath {
			// An extension change installs a new name without replacing it. The old
			// predecessor must still be the exact frozen CURRENT, and an existing
			// different-extension destination is never silently overwritten.
			var verifyErr error
			audioUpgradePredecessor, verifyErr = verifyFrozenAudioUpgradePredecessorPath(ctx, root, input.AudioUpgrade.Current.RelativePath, nodes, input.AudioUpgrade.Current.Ownership)
			if verifyErr != nil {
				return verifyErr
			}
			replaceAllowed, err := executor.repository.CheckPublicationTargetReplacement(ctx, guard, manifest.RelativePath)
			if err != nil || !replaceAllowed {
				return errors.Join(err, errors.New("audio-upgrade namespace replacement authority is unavailable"))
			}
		}
		if audioUpgradePredecessor != nil {
			if err := verifyFrozenAudioUpgradePredecessorIdentity(ctx, root, input.AudioUpgrade.Current.RelativePath, nodes, audioUpgradePredecessor); err != nil {
				return err
			}
		}
		if err := recordSourceRepublishCandidate(); err != nil {
			return err
		}
		if err := mutation.RenameNoReplace(ctx, candidateRoot, tempName, targetParent, targetName); err != nil {
			if matchingMove != nil && errors.Is(err, fs.ErrExist) {
				err = errors.Join(err, recorder.RecordMatchingRecheckMoveCandidate(context.WithoutCancel(ctx), guard, manifest.RelativePath, ""))
			}
			return fmt.Errorf("install publication without replacement: %w", err)
		}
	} else {
		return fmt.Errorf("inspect current publication destination: %w", currentErr)
	}
	installed, err := mutation.OpenExistingRegular(ctx, targetName)
	if err != nil {
		return fmt.Errorf("open installed publication: %w", err)
	}
	installedInfo, err := installed.Stat(ctx)
	if err != nil {
		_ = installed.Close()
		return err
	}
	digest, digestErr := digestRegular(ctx, installed)
	if digestErr == nil && authorizedObservedSourceRepublishTarget.SHA256 != "" {
		afterInfo, statErr := installed.Stat(ctx)
		if statErr != nil || !os.SameFile(installedInfo, afterInfo) || installedInfo.Size() != afterInfo.Size() || !installedInfo.ModTime().Equal(afterInfo.ModTime()) {
			digestErr = errors.Join(statErr, errors.New("installed source-republish candidate changed during identity inspection"))
		} else {
			installedInfo = afterInfo
		}
	}
	closeErr := installed.Close()
	if err := errors.Join(digestErr, closeErr); err != nil {
		return err
	}
	if !installedInfo.Mode().IsRegular() || digest != observation.PayloadSHA256 {
		return errors.New("installed publication does not match the validated candidate")
	}
	size, mtime := installedInfo.Size(), installedInfo.ModTime().UnixMicro()
	installedIdentity := persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: digest}
	if authorizedObservedSourceRepublishTarget.SHA256 != "" {
		resumer, ok := executor.repository.(interface {
			ResumeObservedSourceRepublishPreparation(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationFileIdentity) (bool, error)
		})
		if !ok {
			return errors.New("source-republish observed-target resume capability is unavailable")
		}
		resumed, err := resumer.ResumeObservedSourceRepublishPreparation(ctx, guard, installedIdentity)
		if err != nil || !resumed {
			return errors.Join(err, errors.New("installed source-republish candidate did not authorize preparation settlement"))
		}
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
			Identity: installedIdentity,
		},
	}
	if prepared.CoverEmbedding != nil {
		prepared.CoverEmbedding.Generation = guard.CandidateGeneration
		result.CoverEmbedding = prepared.CoverEmbedding
	}
	committed, err := executor.repository.CommitPublicationResult(context.WithoutCancel(ctx), guard, result)
	if err != nil || !committed {
		return errors.Join(err, errors.New("publication result was not committed"))
	}
	return nil
}

func (executor *PublicationExecutor) installMatchingRecheckSamePath(
	ctx context.Context, guard persistence.PublicationDeliveryGuard, predecessor persistence.PublicationCurrentWitness,
	relativePath string, parent sourcefs.OutputDirectory, mutation sourcefs.OutputMutation, candidateRoot sourcefs.OutputDirectory,
	tempName string, candidateInfo fs.FileInfo, prepared PublicationSimplePreparationResult, observation persistence.PublicationStageObservation, retry bool,
) error {
	repository, ok := executor.repository.(interface {
		InstallMatchingRecheckSamePath(context.Context, persistence.PublicationDeliveryGuard, string, func() (persistence.PublicationResult, error)) error
	})
	if !ok || predecessor.RelativePath != relativePath {
		return persistence.ErrPublicationAdmissionConflict
	}
	targetName := path.Base(relativePath)
	return repository.InstallMatchingRecheckSamePath(context.WithoutCancel(ctx), guard, relativePath, func() (persistence.PublicationResult, error) {
		var result persistence.PublicationResult
		if err := ctx.Err(); err != nil {
			return result, err
		}
		current, openErr := mutation.OpenExistingRegular(ctx, targetName)
		switch {
		case errors.Is(openErr, fs.ErrNotExist) && retry:
			if err := mutation.RenameNoReplace(ctx, candidateRoot, tempName, parent, targetName); err != nil {
				return result, fmt.Errorf("restore missing matching replacement: %w", err)
			}
		case openErr != nil:
			return result, fmt.Errorf("open guarded matching predecessor: %w", openErr)
		default:
			info, statErr := current.Stat(ctx)
			if statErr != nil {
				return result, errors.Join(statErr, current.Close())
			}
			if !retry {
				identity := predecessor.Ownership
				digest, digestErr := digestRegular(ctx, current)
				after, afterErr := current.Stat(ctx)
				if digestErr != nil || afterErr != nil || identity.SizeBytes == nil || identity.MTime == nil ||
					digest != identity.SHA256 || info.Size() != *identity.SizeBytes || info.ModTime().UnixMicro() != *identity.MTime ||
					!os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
					return result, errors.Join(persistence.ErrPublicationAdmissionConflict, digestErr, afterErr, current.Close())
				}
			}
			if err := current.Close(); err != nil {
				return result, err
			}
			replacer, ok := parent.(sourcefs.OutputAtomicReplace)
			if !ok {
				return result, sourcefs.ErrUnsupported
			}
			if err := replacer.AtomicReplaceExisting(ctx, candidateRoot, tempName, candidateInfo, targetName, info); err != nil {
				return result, fmt.Errorf("atomically replace matching predecessor: %w", err)
			}
		}
		// After mutation, finish read-back and SQL settlement even if the
		// original River context was cancelled.
		settleCtx := context.WithoutCancel(ctx)
		installed, err := mutation.OpenExistingRegular(settleCtx, targetName)
		if err != nil {
			return result, err
		}
		info, statErr := installed.Stat(settleCtx)
		digest, digestErr := digestRegular(settleCtx, installed)
		if err := errors.Join(statErr, digestErr, installed.Close()); err != nil {
			return result, err
		}
		if !info.Mode().IsRegular() || digest != observation.PayloadSHA256 {
			return result, errors.New("installed matching publication does not match the validated candidate")
		}
		size, mtime := info.Size(), info.ModTime().UnixMicro()
		if prepared.CoverEmbedding != nil {
			prepared.CoverEmbedding.Generation = guard.CandidateGeneration
		}
		result = persistence.PublicationResult{
			Observation: observation, InitialLyrics: prepared.InitialLyrics, CoverEmbedding: prepared.CoverEmbedding,
			InstalledOwnership: persistence.PublicationCurrentOwnership{Version: persistence.PublicationCurrentOwnershipVersion,
				Identity: persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: digest}},
		}
		return result, nil
	})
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
		hold.RelativePath != input.RelativePath || hold.SizeBytes != input.SizeBytes || !hold.Mtime.Equal(input.MTime) {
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
	if !info.Mode().IsRegular() || info.Size() != size || !info.ModTime().UTC().Truncate(time.Microsecond).Equal(mtime) {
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
		if !info.Mode().IsRegular() || info.Size() != input.SizeBytes || !sourceScanMtime(info.ModTime()).Equal(input.MTime) {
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

func (executor *PublicationExecutor) checkPublicationResultCurrent(ctx context.Context, guard persistence.PublicationDeliveryGuard) error {
	current, err := executor.repository.CheckPublicationResultCurrent(ctx, guard)
	if err != nil || !current {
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
	if !before.Mode().IsRegular() || before.Size() != *ownership.SizeBytes || before.ModTime().UnixMicro() != *ownership.MTime {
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
		case !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime().UnixMicro() != after.ModTime().UnixMicro():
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
	if before.Size() != *ownership.SizeBytes || before.ModTime().UnixMicro() != *ownership.MTime {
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
	if !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime().UnixMicro() != after.ModTime().UnixMicro() || digest != ownership.SHA256 {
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

// verifyFrozenAudioUpgradePredecessorPath opens the CURRENT predecessor by its
// frozen relative path and requires the exact witness. It is used when the
// upgrade installs a different extension and therefore does not replace the
// predecessor name.
func verifyFrozenAudioUpgradePredecessorPath(ctx context.Context, root sourcefs.OutputDirectory, relativePath string, nodes []persistence.PublicationNamespaceNode, ownership persistence.PublicationFileIdentity) (fs.FileInfo, error) {
	parent, err := openPublicationTargetParent(ctx, root, relativePath, nodes)
	if err != nil {
		return nil, fmt.Errorf("open current audio-upgrade parent: %w", err)
	}
	if parent != root {
		defer func() { _ = parent.Close() }()
	}
	mutation, ok := parent.(sourcefs.OutputMutation)
	if !ok {
		return nil, errors.New("native current publication inspection is unavailable")
	}
	return reopenFrozenAudioUpgradePredecessor(ctx, mutation, path.Base(relativePath), ownership)
}

// verifyFrozenAudioUpgradePredecessorIdentity checks that the predecessor is
// still the object verified immediately before a different-extension install.
func verifyFrozenAudioUpgradePredecessorIdentity(ctx context.Context, root sourcefs.OutputDirectory, relativePath string, nodes []persistence.PublicationNamespaceNode, expected fs.FileInfo) error {
	parent, err := openPublicationTargetParent(ctx, root, relativePath, nodes)
	if err != nil {
		return fmt.Errorf("open current audio-upgrade parent: %w", err)
	}
	if parent != root {
		defer func() { _ = parent.Close() }()
	}
	mutation, ok := parent.(sourcefs.OutputMutation)
	if !ok {
		return errors.New("native current publication inspection is unavailable")
	}
	file, err := mutation.OpenExistingRegular(ctx, path.Base(relativePath))
	if err != nil {
		return fmt.Errorf("reopen current audio-upgrade publication: %w", err)
	}
	info, statErr := file.Stat(ctx)
	closeErr := file.Close()
	if err := errors.Join(statErr, closeErr); err != nil {
		return fmt.Errorf("inspect current audio-upgrade publication: %w", err)
	}
	if expected == nil || !os.SameFile(expected, info) || expected.Size() != info.Size() || expected.ModTime().UnixMicro() != info.ModTime().UnixMicro() {
		return errors.New("current audio-upgrade publication changed before installation")
	}
	return nil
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
