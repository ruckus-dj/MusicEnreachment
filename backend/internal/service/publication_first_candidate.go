package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationCandidateStore interface {
	publicationStagingStore
	CheckFirstPublicationCandidateCurrent(context.Context, persistence.PublicationDeliveryGuard) (bool, error)
	CommitPublicationPreparedCandidate(context.Context, persistence.RiverInserter, persistence.PublicationDeliveryGuard, persistence.PublicationPreparedCandidate) (bool, error)
	InstallPreparedPublicationCandidate(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationResult, func(context.Context) error) (bool, error)
}

func (executor *PublicationExecutor) prepareFirstPublicationCandidate(
	ctx context.Context,
	attempt *persistence.TrackPublicationAttempt,
	input persistence.PublicationInputs,
	guard persistence.PublicationDeliveryGuard,
	outputPath string,
	root sourcefs.OutputDirectory,
	commands *simplePublicationTrackingRunner,
) (resultErr error) {
	store, ok := executor.repository.(publicationCandidateStore)
	refresh := input.ProviderTags != nil && input.ProviderTags.Refresh != nil
	if !ok || executor.candidateJobs == nil || attempt.PreparedCandidate != nil || (input.Audio == nil && !refresh) ||
		input.SourceRepublish != nil {
		return errors.New("publication candidate preparation is unavailable")
	}
	manifest, nodes, err := publicationTarget(attempt.NamespaceManifest)
	if err != nil {
		return err
	}
	if !publicationTargetIsExactlyReserved(manifest, nodes) {
		return persistence.ErrPublicationAdmissionConflict
	}
	if refresh {
		current := input.Rewrite
		if input.Validate() != nil || current == nil || attempt.ExpectedGeneration == nil ||
			*attempt.ExpectedGeneration != current.CurrentGeneration ||
			input.ProviderTags.Refresh.TargetRelativePath != manifest.RelativePath {
			return persistence.ErrPublicationAdmissionConflict
		}
		if current.Ownership.SizeBytes == nil || *current.Ownership.SizeBytes > publicationStagingFinalBytes {
			return errors.New("current publication exceeds the preparation size limit")
		}
		if err := executor.checkSimplePublicationCurrent(ctx, guard, input); err != nil {
			return err
		}
	} else if input.AudioUpgrade == nil {
		if attempt.ExpectedGeneration != nil {
			return errors.New("publication candidate preparation is unavailable")
		}
		if err := checkFirstPublicationCandidateCurrent(ctx, store, guard); err != nil {
			return err
		}
	} else {
		current := input.AudioUpgrade.Current
		expected, targetErr := audioUpgradeTargetRelativePath(current.RelativePath, input.Format, inputAudioFacts(input).AudioSourceFacts())
		if input.Validate() != nil || attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != current.Generation ||
			targetErr != nil || expected != manifest.RelativePath {
			return persistence.ErrPublicationAdmissionConflict
		}
		if current.Ownership.SizeBytes == nil || *current.Ownership.SizeBytes > publicationStagingFinalBytes {
			return errors.New("current publication exceeds the preparation size limit")
		}
		if err := executor.checkSimplePublicationCurrent(ctx, guard, input); err != nil {
			return err
		}
	}
	if input.Audio != nil {
		if _, err := executor.openSimpleAudioSource(ctx, guard, *input.Audio); err != nil {
			return err
		}
		if input.Audio.SizeBytes > publicationStagingAudioBytes {
			return errors.New("publication source exceeds the preparation size limit")
		}
	}
	preparation, err := executor.simplePublicationPreparation(ctx, attempt, input, guard, commands)
	if err != nil {
		return err
	}
	staging, err := openPublicationStaging(ctx, root, outputPath, true)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, staging.close()) }()
	work, err := staging.reserve(ctx, store)
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, work.dir.Close())
		if commands.QuiescenceUnknown() {
			// A runner that cannot prove that it returned cannot free either
			// the space or the writer fence while this process is still alive.
			retainPublicationStagingLease(work.lease)
			return
		}
		resultErr = errors.Join(resultErr, work.lease.Close())
	}()
	ctx = tools.WithPublicationStagingLease(ctx, work.lease)
	fileName := "candidate" + path.Ext(manifest.RelativePath)
	privateSource := filepath.Join(work.absolute, simplePublicationPrivateInputName)
	if err := work.verify(ctx); err != nil {
		return err
	}
	if input.Audio != nil {
		if err := copyHeldPublicationSource(ctx, input.Audio, privateSource); err != nil {
			return err
		}
	}
	preparation.PrivateAudioInput = true
	preparation.AudioCandidateLimit = publicationStagingAudioBytes
	var prepared PublicationSimplePreparationResult
	if refresh {
		current := input.Rewrite
		parent, chain, openErr := openExistingPublicationParent(ctx, root, current.RelativePath)
		if openErr != nil {
			return openErr
		}
		defer closeOutputChain(chain)
		mutation, ok := parent.(sourcefs.OutputMutation)
		if !ok {
			return errors.New("native current publication inspection is unavailable")
		}
		file, openErr := mutation.OpenExistingRegular(ctx, path.Base(current.RelativePath))
		if openErr != nil {
			return fmt.Errorf("open current provider-tag publication: %w", openErr)
		}
		inspection := filepath.Join(work.absolute, "current"+path.Ext(current.RelativePath))
		copyErr := copyFrozenAudioUpgradeInspection(ctx, file, current.Ownership, inspection)
		if err := errors.Join(copyErr, file.Close()); err != nil {
			return err
		}
		prepared, err = preparation.PrepareProviderTags(ctx, input, inspection, work.absolute, filepath.Join(work.absolute, fileName))
	} else if input.AudioUpgrade == nil {
		prepared, err = preparation.Prepare(ctx, input, privateSource, work.absolute, filepath.Join(work.absolute, fileName))
	} else {
		current := input.AudioUpgrade.Current
		parent, chain, openErr := openExistingPublicationParent(ctx, root, current.RelativePath)
		if openErr != nil {
			return openErr
		}
		defer closeOutputChain(chain)
		mutation, ok := parent.(sourcefs.OutputMutation)
		if !ok {
			return errors.New("native current publication inspection is unavailable")
		}
		file, openErr := mutation.OpenExistingRegular(ctx, path.Base(current.RelativePath))
		if openErr != nil {
			return fmt.Errorf("open current audio-upgrade publication: %w", openErr)
		}
		inspection := filepath.Join(work.absolute, "current"+path.Ext(current.RelativePath))
		copyErr := copyFrozenAudioUpgradeInspection(ctx, file, current.Ownership, inspection)
		if err := errors.Join(copyErr, file.Close()); err != nil {
			return err
		}
		prepared, err = preparation.PrepareAudioUpgrade(ctx, input, privateSource, inspection, work.absolute, filepath.Join(work.absolute, fileName))
	}
	if err != nil {
		return err
	}
	if commands.QuiescenceUnknown() {
		return errors.New("publication command quiescence is unknown")
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	identity, info, digest, err := observePublicationCandidate(ctx, work.dir, fileName, true)
	if err != nil {
		return err
	}
	if digest != prepared.Observation.PayloadSHA256 || info.Size() > publicationStagingFinalBytes {
		return errors.New("publication staging file does not match the validated candidate or exceeds its size limit")
	}
	syncer, ok := work.dir.(sourcefs.OutputRegularFileSync)
	if !ok {
		return errors.New("publication staging file sync is unavailable")
	}
	if err := syncer.SyncExistingRegular(ctx, fileName, info); err != nil {
		return fmt.Errorf("sync prepared publication candidate: %w", err)
	}
	// This second name allocates no audio storage. It pins the native file
	// identity across the rename and rules out inode reuse after target
	// deletion, including replacement with a byte-identical copy.
	if err := os.Link(filepath.Join(work.absolute, fileName), filepath.Join(work.absolute, publicationStagingWitness)); err != nil {
		return fmt.Errorf("retain publication candidate identity witness: %w", err)
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	if err := verifyPublicationCandidateMeasurement(ctx, work.dir, publicationStagingWitness, identity, info); err != nil {
		return err
	}
	if err := work.removeFilesExcept(ctx, fileName, publicationStagingWriterLock, publicationStagingWitness); err != nil {
		return err
	}
	if err := syncPublicationDirectories(ctx, work.dir, staging.dir, staging.analysis, root); err != nil {
		return err
	}
	if input.Audio != nil {
		if _, err := executor.openSimpleAudioSource(ctx, guard, *input.Audio); err != nil {
			return err
		}
	} else if err := executor.checkSimplePublicationCurrent(ctx, guard, input); err != nil {
		return err
	}
	size, mtime := info.Size(), info.ModTime().UnixMicro()
	prepared.Observation.RelativePath = manifest.RelativePath
	if prepared.CoverEmbedding != nil {
		prepared.CoverEmbedding.Generation = guard.CandidateGeneration
	}
	receipt := persistence.PublicationPreparedCandidate{
		DirectoryName:     work.name,
		FileName:          fileName,
		OutputIdentity:    persistence.PublicationDirectoryIdentity(staging.rootIdentity),
		DirectoryIdentity: persistence.PublicationDirectoryIdentity(work.identity),
		FileIdentity:      persistence.PublicationDirectoryIdentity(identity),
		InputsDigest:      persistence.PublicationPreparedCandidateInputsDigest(attempt),
		Result: persistence.PublicationResult{
			Observation:          prepared.Observation,
			PreservedAudioSHA256: prepared.PreservedAudioSHA256,
			InitialLyrics:        prepared.InitialLyrics,
			CoverEmbedding:       prepared.CoverEmbedding,
			InstalledOwnership: persistence.PublicationCurrentOwnership{
				Version:  persistence.PublicationCurrentOwnershipVersion,
				Identity: persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: digest},
			},
		},
	}
	committed, err := store.CommitPublicationPreparedCandidate(ctx, executor.candidateJobs, guard, receipt)
	if err != nil {
		// Commit errors can be ambiguous. Only the lease-aware sweep (which
		// rereads the durable receipt) can decide whether to discard the file.
		return fmt.Errorf("hand off prepared publication candidate: %w", err)
	}
	if !committed {
		return river.JobCancel(persistence.ErrPublicationAdmissionConflict)
	}
	return nil
}

func (executor *PublicationExecutor) installFirstPublicationCandidate(
	ctx context.Context,
	attempt *persistence.TrackPublicationAttempt,
	input persistence.PublicationInputs,
	guard persistence.PublicationDeliveryGuard,
	root sourcefs.OutputDirectory,
) (resultErr error) {
	store, ok := executor.repository.(publicationCandidateStore)
	refresh := input.ProviderTags != nil && input.ProviderTags.Refresh != nil
	if !ok || (input.Audio == nil && !refresh) || attempt.PreparedCandidate == nil {
		return errors.New("publication candidate installation is unavailable")
	}
	receipt := attempt.PreparedCandidate
	manifest, nodes, err := publicationTarget(attempt.NamespaceManifest)
	if err != nil {
		return err
	}
	if !publicationTargetIsExactlyReserved(manifest, nodes) || manifest.RelativePath != receipt.Result.Observation.RelativePath ||
		receipt.FileName != "candidate"+path.Ext(manifest.RelativePath) ||
		receipt.InputsDigest != persistence.PublicationPreparedCandidateInputsDigest(attempt) {
		return persistence.ErrPublicationAdmissionConflict
	}
	var predecessorPath string
	var predecessorOwnership persistence.PublicationFileIdentity
	if refresh {
		if input.Validate() != nil || input.Rewrite == nil || attempt.ExpectedGeneration == nil ||
			*attempt.ExpectedGeneration != input.Rewrite.CurrentGeneration ||
			input.ProviderTags.Refresh.TargetRelativePath != manifest.RelativePath {
			return persistence.ErrPublicationAdmissionConflict
		}
		predecessorPath, predecessorOwnership = input.Rewrite.RelativePath, input.Rewrite.Ownership
	} else if input.AudioUpgrade == nil {
		if err := checkFirstPublicationCandidateCurrent(ctx, store, guard); err != nil {
			return err
		}
	} else {
		expected, targetErr := audioUpgradeTargetRelativePath(input.AudioUpgrade.Current.RelativePath, input.Format, inputAudioFacts(input).AudioSourceFacts())
		if input.Validate() != nil || targetErr != nil || expected != manifest.RelativePath ||
			attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != input.AudioUpgrade.Current.Generation {
			return persistence.ErrPublicationAdmissionConflict
		}
		predecessorPath, predecessorOwnership = input.AudioUpgrade.Current.RelativePath, input.AudioUpgrade.Current.Ownership
	}
	if input.Audio != nil {
		if _, err := executor.openSimpleAudioSource(ctx, guard, *input.Audio); err != nil {
			return err
		}
	}
	staging, err := openPublicationStaging(ctx, root, "", false)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, staging.close()) }()
	if staging.rootIdentity != sourcefs.DirectoryIdentity(receipt.OutputIdentity) {
		return errors.New("publication output directory changed after preparation")
	}
	work, err := staging.openCandidate(ctx, receipt.DirectoryName)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, work.dir.Close()) }()
	if work.identity != sourcefs.DirectoryIdentity(receipt.DirectoryIdentity) {
		return errors.New("publication candidate directory changed after preparation")
	}
	// Target path creation is deliberately left to the installer.
	parent, err := openPublicationTargetParent(ctx, root, manifest.RelativePath, nodes)
	if err != nil {
		return err
	}
	if parent != root {
		defer func() { resultErr = errors.Join(resultErr, parent.Close()) }()
	}
	_, chain, err := openExistingPublicationParent(ctx, root, manifest.RelativePath)
	if err != nil {
		return err
	}
	defer closeOutputChain(chain)
	parentIdentity, err := parent.Identity(ctx)
	if err != nil {
		return err
	}
	if parentIdentity.Volume != work.identity.Volume || parentIdentity.Platform != work.identity.Platform {
		return errors.New("publication target is not on the candidate filesystem")
	}
	targetName := path.Base(manifest.RelativePath)
	candidateParent, candidateName := work.dir, receipt.FileName
	native, info, digest, err := observePublicationCandidate(ctx, work.dir, receipt.FileName, true)
	alreadyMoved := errors.Is(err, fs.ErrNotExist)
	if alreadyMoved {
		// The receipt can outlive an atomic rename. Byte equality alone cannot
		// adopt somebody else's file, even if they copied the exact contents.
		candidateParent, candidateName = parent, targetName
		native, info, digest, err = observePublicationCandidate(ctx, parent, targetName, true)
	}
	if err != nil {
		return fmt.Errorf("read publication installation candidate: %w", err)
	}
	recorded := receipt.Result.InstalledOwnership.Identity
	if native != sourcefs.DirectoryIdentity(receipt.FileIdentity) || digest != recorded.SHA256 ||
		recorded.SizeBytes == nil || info.Size() != *recorded.SizeBytes ||
		recorded.MTime == nil || info.ModTime().UnixMicro() != *recorded.MTime {
		return errors.New("publication installation candidate does not match the prepared file")
	}
	if err := verifyPublicationCandidateMeasurement(ctx, work.dir, publicationStagingWitness, native, info); err != nil {
		return err
	}
	mutation, ok := parent.(sourcefs.OutputMutation)
	if !ok {
		return errors.New("native publication installation is unavailable")
	}
	result := receipt.Result
	result.ProviderRefreshNativeRecovery = refresh && alreadyMoved
	var oldInfo fs.FileInfo
	var oldParent sourcefs.OutputDirectory
	var oldChain []recoveryDirectory
	var oldMutation sourcefs.OutputMutation
	samePath := predecessorPath != "" && predecessorPath == manifest.RelativePath
	if predecessorPath != "" && (!alreadyMoved || !samePath) {
		oldPath := predecessorPath
		oldParent, oldChain, err = openExistingPublicationParent(ctx, root, oldPath)
		if err != nil {
			return err
		}
		defer closeOutputChain(oldChain)
		oldMutation, ok = oldParent.(sourcefs.OutputMutation)
		if !ok {
			return errors.New("native current publication inspection is unavailable")
		}
		oldInfo, err = reopenFrozenAudioUpgradePredecessor(ctx, oldMutation, path.Base(oldPath), predecessorOwnership)
		if err != nil {
			return err
		}
		if !samePath {
			previous, readErr := executor.repository.ReadPublicationObsoleteOutputCandidate(ctx, guard, manifest.RelativePath)
			if readErr != nil || previous == nil || previous.Publication.RelativePath != oldPath {
				return errors.Join(readErr, persistence.ErrPublicationAdmissionConflict)
			}
			outputPath, configured, outputErr := executor.registry.GetOutputDirectory(ctx)
			if outputErr != nil || !configured {
				return errors.Join(outputErr, errors.New("publication output directory is unavailable"))
			}
			result.ObsoleteOutputCleanup, err = captureObsoletePublicationOutput(ctx, root, outputPath, previous.Publication, previous.NamespaceClaimID)
			if err != nil {
				return err
			}
			oldParentID, identityErr := oldParent.Identity(ctx)
			if identityErr != nil || oldParentID != sourcefs.DirectoryIdentity(result.ObsoleteOutputCleanup.ParentIdentity) {
				return errors.Join(identityErr, errors.New("audio-upgrade current parent changed"))
			}
		}
	}
	committed, err := store.InstallPreparedPublicationCandidate(ctx, guard, result, func(ctx context.Context) error {
		if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
			return err
		}
		verifiedParent, err := chain[len(chain)-1].dir.Identity(ctx)
		if err != nil || verifiedParent != parentIdentity {
			return errors.Join(err, errors.New("publication destination parent changed"))
		}
		if err := work.verify(ctx); err != nil {
			return err
		}
		if err := verifyPublicationCandidateMeasurement(ctx, work.dir, publicationStagingWitness, native, info); err != nil {
			return err
		}
		if err := verifyPublicationCandidateMeasurement(ctx, candidateParent, candidateName, native, info); err != nil {
			return err
		}
		if result.ProviderRefreshNativeRecovery {
			// Recovery never performs a rename. Recheck that the prepared source
			// is still absent while the target remains the measured native inode.
			_, _, _, err := observePublicationCandidate(ctx, work.dir, receipt.FileName, false)
			if !errors.Is(err, fs.ErrNotExist) {
				return errors.Join(err, errors.New("publication recovery candidate unexpectedly exists"))
			}
		}
		// The guarded transaction holds database authority, but an external
		// writer may have changed the source while the candidate was hashed.
		if audio := input.Audio; audio != nil {
			if _, err := resolveSimpleAudioSourcePath(ctx, audio.ConfiguredRootPath, audio.RelativePath, audio.SizeBytes, audio.MTime); err != nil {
				return err
			}
		}
		if oldInfo != nil {
			if err := verifyPublicationParentChain(ctx, root, oldChain); err != nil {
				return err
			}
			current, err := reopenFrozenAudioUpgradePredecessor(ctx, oldMutation, path.Base(predecessorPath), predecessorOwnership)
			if err != nil || !samePublicationCandidateMeasurement(oldInfo, current) {
				return errors.Join(err, errors.New("audio-upgrade current publication changed"))
			}
		}
		if !alreadyMoved {
			if samePath {
				replacer, ok := parent.(sourcefs.OutputAtomicReplace)
				if !ok {
					return errors.New("native atomic publication replacement is unavailable")
				}
				if err := replacer.AtomicReplaceExisting(ctx, work.dir, receipt.FileName, info, targetName, oldInfo); err != nil {
					return fmt.Errorf("replace current publication with prepared candidate: %w", err)
				}
			} else if err := mutation.RenameNoReplace(ctx, work.dir, receipt.FileName, parent, targetName); err != nil {
				return fmt.Errorf("install prepared publication without replacing the target: %w", err)
			}
		}
		// Once the native mutation has happened, finish the identity and
		// durability checks even if River cancels this delivery. PostgreSQL may
		// still roll back; a later delivery can recover from the same receipt.
		nativeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := verifyPublicationCandidateMeasurement(nativeCtx, parent, targetName, native, info); err != nil {
			return err
		}
		if err := syncPublicationDirectories(nativeCtx, work.dir); err != nil {
			return err
		}
		for i := len(chain) - 1; i >= 0; i-- {
			if err := syncPublicationDirectories(nativeCtx, chain[i].dir); err != nil {
				return err
			}
		}
		return verifyPublicationParentChain(nativeCtx, root, chain)
	})
	if err != nil || !committed {
		return errors.Join(err, errors.New("prepared publication result was not committed"))
	}
	// The receipt is consumed only after a successful commit. Cleanup is
	// best-effort and must not turn a committed publication into a failure.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	outputPath, configured, cleanupErr := executor.registry.GetOutputDirectory(cleanupCtx)
	if cleanupErr == nil && configured {
		cleanupErr = removeCommittedPublicationStaging(cleanupCtx, store, outputPath, *receipt, info)
	}
	if cleanupErr != nil {
		slog.WarnContext(cleanupCtx, "clean committed publication staging", "error", cleanupErr)
	}
	return nil
}

func checkFirstPublicationCandidateCurrent(ctx context.Context, store publicationCandidateStore, guard persistence.PublicationDeliveryGuard) error {
	current, err := store.CheckFirstPublicationCandidateCurrent(ctx, guard)
	if err != nil {
		return err
	}
	if !current {
		return river.JobCancel(persistence.ErrPublicationAdmissionConflict)
	}
	return nil
}

func observePublicationCandidate(ctx context.Context, dir sourcefs.OutputDirectory, name string, hash bool) (
	_ sourcefs.DirectoryIdentity, _ fs.FileInfo, _ string, resultErr error,
) {
	mutation, ok := dir.(sourcefs.OutputMutation)
	if !ok {
		return sourcefs.DirectoryIdentity{}, nil, "", errors.New("native publication candidate inspection is unavailable")
	}
	file, err := mutation.OpenExistingRegular(ctx, name)
	if err != nil {
		return sourcefs.DirectoryIdentity{}, nil, "", err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	identity, err := sourcefs.RegularFileIdentity(ctx, file)
	if err != nil {
		return identity, nil, "", err
	}
	info, err := file.Stat(ctx)
	if err != nil || !hash {
		return identity, info, "", err
	}
	if info.Size() > publicationStagingFinalBytes {
		return identity, nil, "", errors.New("publication candidate exceeds the preparation size limit")
	}
	digest, err := digestRegular(ctx, file)
	if err != nil {
		return identity, nil, "", err
	}
	after, err := file.Stat(ctx)
	if err != nil || !samePublicationCandidateMeasurement(info, after) {
		return identity, nil, "", errors.Join(err, errors.New("publication candidate changed during checksum verification"))
	}
	return identity, after, digest, nil
}

func verifyPublicationCandidateMeasurement(ctx context.Context, dir sourcefs.OutputDirectory, name string, identity sourcefs.DirectoryIdentity, expected fs.FileInfo) error {
	actualIdentity, actual, _, err := observePublicationCandidate(ctx, dir, name, false)
	if err != nil || actualIdentity != identity || !samePublicationCandidateMeasurement(expected, actual) {
		return errors.Join(err, errors.New("publication candidate changed before settlement"))
	}
	return nil
}

func samePublicationCandidateMeasurement(a, b fs.FileInfo) bool {
	return a != nil && b != nil && b.Mode().IsRegular() &&
		a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

func syncPublicationDirectories(ctx context.Context, directories ...sourcefs.OutputDirectory) error {
	for _, directory := range directories {
		if syncer, ok := directory.(sourcefs.OutputDirectorySync); ok {
			// Windows has an atomic native rename but does not support a
			// pinned-directory flush. The file itself was flushed before the
			// handoff. Recovery there guarantees backend-process restart, not
			// survival of a machine power loss before NTFS flushes its journal.
			if err := syncer.SyncDirectory(ctx); err != nil && !errors.Is(err, sourcefs.ErrUnsupported) {
				return fmt.Errorf("sync publication directory entries: %w", err)
			}
		}
	}
	return nil
}
