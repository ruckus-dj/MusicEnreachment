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
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// ErrPublicationStagingWriterBusy means another delivery still holds the staging writer lease.
var ErrPublicationStagingWriterBusy = errors.New("publication staging writer lease is held")

type publicationCandidateStore interface {
	publicationStagingStore
	CheckFirstPublicationCandidateCurrent(context.Context, persistence.PublicationDeliveryGuard) (bool, error)
	CommitPublicationPreparedCandidate(context.Context, persistence.RiverInserter, persistence.PublicationDeliveryGuard, persistence.PublicationPreparedCandidate) (bool, error)
	InstallPreparedPublicationCandidate(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationResult, func(context.Context) error) (bool, error)
	PendingPreparedPublicationInstall(context.Context, persistence.PublicationDeliveryGuard) (uuid.UUID, error)
	AbortUnstartedPreparedPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) error
}

type preparedAbortStore interface {
	publicationWorkspaceCleanupRepository
	MarkPreparedPublicationWorkspaceAborted(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationPreparedCandidate) error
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
		current, err := store.CheckFirstPublicationCandidateCurrent(ctx, guard)
		if err != nil {
			return err
		}
		if !current {
			if attempt.CurrentFirstScope != nil {
				return persistence.ErrPublicationAdmissionConflict // the retry rereads the plan
			}
			return river.JobCancel(persistence.ErrPublicationAdmissionConflict)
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
	work, err := executor.allocatePreparedPublicationStaging(ctx, guard, store, root, outputPath)
	if err != nil {
		return err
	}
	staging := work.staging
	defer func() { resultErr = errors.Join(resultErr, staging.close()) }()
	fileName := "candidate" + path.Ext(manifest.RelativePath)
	files := &preparedPublicationFiles{
		work: work, candidateName: fileName, scratch: make(map[string]fs.FileInfo),
	}
	preparation.preparedFiles = files
	receipt := persistence.PublicationPreparedCandidate{OutputPath: filepath.Clean(outputPath), DirectoryName: work.name}
	private := true
	defer func() {
		resultErr = errors.Join(resultErr, files.finish(ctx, store, guard, receipt, private && resultErr != nil, commands.QuiescenceUnknown()))
		if resultErr == nil {
			// A referenced file is charged at the smaller bound only after
			// .writer has been released.
			if waker, ok := store.(interface{ WakePublicationStagingWaiter(context.Context) }); ok {
				waker.WakePublicationStagingWaiter(ctx)
			}
		}
	}()
	withLease := func(run func(context.Context) (PublicationSimplePreparationResult, error)) (PublicationSimplePreparationResult, error) {
		var prepared PublicationSimplePreparationResult
		err := work.lease.Borrow(ctx, func(file *os.File) error {
			result, err := run(tools.WithPublicationStagingLease(ctx, file))
			prepared = result
			return err
		})
		return prepared, err
	}
	privateSource := filepath.Join(work.absolute, simplePublicationPrivateInputName)
	if err := work.verify(ctx); err != nil {
		return err
	}
	if input.Audio != nil {
		if err := copyHeldPublicationSource(ctx, input.Audio, privateSource, files.recordScratchCopy(ctx, privateSource)); err != nil {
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
		copyErr := copyFrozenAudioUpgradeInspection(ctx, file, current.Ownership, inspection, files.recordScratchCopy(ctx, inspection))
		if err := errors.Join(copyErr, file.Close()); err != nil {
			return err
		}
		prepared, err = withLease(func(ctx context.Context) (PublicationSimplePreparationResult, error) {
			return preparation.PrepareProviderTags(ctx, input, inspection, work.absolute, filepath.Join(work.absolute, fileName))
		})
	} else if input.AudioUpgrade == nil {
		prepared, err = withLease(func(ctx context.Context) (PublicationSimplePreparationResult, error) {
			return preparation.Prepare(ctx, input, privateSource, work.absolute, filepath.Join(work.absolute, fileName))
		})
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
		copyErr := copyFrozenAudioUpgradeInspection(ctx, file, current.Ownership, inspection, files.recordScratchCopy(ctx, inspection))
		if err := errors.Join(copyErr, file.Close()); err != nil {
			return err
		}
		prepared, err = withLease(func(ctx context.Context) (PublicationSimplePreparationResult, error) {
			return preparation.PrepareAudioUpgrade(ctx, input, privateSource, inspection, work.absolute, filepath.Join(work.absolute, fileName))
		})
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
	// Verify the prepared bytes against the inspector's audio evidence before
	// handing it off. Recovery uses this digest when the private leaf is gone.
	info, digest, err := observePublicationCandidate(ctx, work.dir, fileName, true)
	if err != nil {
		return err
	}
	if !files.matchesCandidate(info) || digest != prepared.Observation.PayloadSHA256 || info.Size() > publicationStagingFinalBytes {
		return errors.New("publication staging file does not match the validated candidate or exceeds its size limit")
	}
	size, mtime := info.Size(), fileversion.NormalizeMTime(info.ModTime()).UnixMicro()
	receipt.FileName = fileName
	receipt.Result.InstalledOwnership = persistence.PublicationCurrentOwnership{
		Version:  persistence.PublicationCurrentOwnershipVersion,
		Identity: persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: digest},
	}
	prepared.Observation.RelativePath = manifest.RelativePath
	if prepared.CoverEmbedding != nil {
		prepared.CoverEmbedding.Generation = guard.CandidateGeneration
	}
	receipt.InputsDigest = persistence.PublicationPreparedCandidateInputsDigest(attempt)
	receipt.Result.Observation = prepared.Observation
	receipt.Result.PreservedAudioSHA256 = prepared.PreservedAudioSHA256
	receipt.Result.InitialLyrics = prepared.InitialLyrics
	receipt.Result.CoverEmbedding = prepared.CoverEmbedding
	syncer, ok := work.dir.(sourcefs.OutputRegularFileSync)
	if !ok {
		return errors.New("publication staging file sync is unavailable")
	}
	if err := syncer.SyncExistingRegular(ctx, fileName, info); err != nil {
		return fmt.Errorf("sync prepared publication candidate: %w", err)
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	if err := files.prune(ctx, true); err != nil {
		return err
	}
	clear(files.scratch)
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
	if err := executor.verifyPreparedPublicationRoot(ctx, root, outputPath); err != nil {
		return err
	}
	// Once COMMIT is possible, only an explicit noncommit result can
	// return custody to this producer. Never infer it from a missing row.
	private = false
	committed, err := store.CommitPublicationPreparedCandidate(ctx, executor.candidateJobs, guard, receipt)
	private = !committed && (err == nil || errors.Is(err, persistence.ErrPreparedHandoffNotCommitted))
	if err != nil {
		return fmt.Errorf("hand off prepared publication candidate: %w", err)
	}
	if !committed {
		if attempt.CurrentFirstScope != nil {
			// A new input may have invalidated this preparation, not the
			// confirmed grant. Let River retry from a new worker-start plan.
			return persistence.ErrPublicationAdmissionConflict
		}
		return river.JobCancel(persistence.ErrPublicationAdmissionConflict)
	}
	return nil
}

func (files *preparedPublicationFiles) finish(ctx context.Context, store publicationStagingStore,
	guard persistence.PublicationDeliveryGuard, receipt persistence.PublicationPreparedCandidate, abort, quiescenceUnknown bool,
) error {
	work := files.work
	if quiescenceUnknown {
		// An unsettled writer may still use the files, or launch descendants.
		retainPublicationStagingLease(work.lease)
		return work.dir.Close()
	}
	abortStore, ok := store.(preparedAbortStore)
	if !abort || !ok {
		return errors.Join(work.dir.Close(), work.lease.Close())
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// Once the full digest is available, retain the journal's stronger
	// payload check and restartable unlink. Only earlier failures need
	// producer-local removal before recording a marker-only abort.
	err := files.prune(ctx, receipt.FileName != "")
	if err == nil {
		err = syncPublicationDirectories(ctx, work.dir)
	}
	if err == nil {
		err = abortStore.MarkPreparedPublicationWorkspaceAborted(ctx, guard, receipt)
	}
	if err = errors.Join(err, work.dir.Close(), work.lease.Close()); err != nil {
		return fmt.Errorf("abort prepared publication workspace: %w", err)
	}
	return work.cleanRegisteredWorkspace(ctx, abortStore)
}

func (executor *PublicationExecutor) installFirstPublicationCandidate(
	ctx context.Context,
	attempt *persistence.TrackPublicationAttempt,
	input persistence.PublicationInputs,
	guard persistence.PublicationDeliveryGuard,
	outputPath string,
	root sourcefs.OutputDirectory,
	work *publicationStagingCandidate,
	releaseWriter func(),
) (resultErr error) {
	store, ok := executor.repository.(publicationCandidateStore)
	refresh := input.ProviderTags != nil && input.ProviderTags.Refresh != nil
	if !ok || (input.Audio == nil && !refresh) || attempt.PreparedCandidate == nil ||
		work == nil || work.installLease == nil || work.name != attempt.PreparedCandidate.DirectoryName {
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
	if receipt.OutputPath != filepath.Clean(outputPath) {
		return errors.New("publication output path changed after preparation")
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
	} else if input.AudioUpgrade != nil {
		expected, targetErr := audioUpgradeTargetRelativePath(input.AudioUpgrade.Current.RelativePath, input.Format, inputAudioFacts(input).AudioSourceFacts())
		if input.Validate() != nil || targetErr != nil || expected != manifest.RelativePath ||
			attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != input.AudioUpgrade.Current.Generation {
			return persistence.ErrPublicationAdmissionConflict
		}
		predecessorPath, predecessorOwnership = input.AudioUpgrade.Current.RelativePath, input.AudioUpgrade.Current.Ownership
	}
	samePath := predecessorPath != "" && predecessorPath == manifest.RelativePath
	recorded := receipt.Result.InstalledOwnership.Identity
	if samePath && sameRecordedPublicationVersion(recorded, predecessorOwnership) {
		return river.JobCancel(filedecision.WithKind(errors.New("cannot distinguish the prepared file from CURRENT by size and modification time; inspect the target and retained candidate"), filedecision.RecoveryRequired))
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	info, _, err := observePublicationCandidate(ctx, work.dir, receipt.FileName, false)
	alreadyMoved := errors.Is(err, fs.ErrNotExist)
	if err != nil && !alreadyMoved {
		return fmt.Errorf("read prepared publication candidate: %w", err)
	}
	pending, err := store.PendingPreparedPublicationInstall(ctx, guard)
	requiresRecovery := alreadyMoved || pending != uuid.Nil || err != nil
	defer func() {
		if requiresRecovery || errors.Is(resultErr, persistence.ErrPreparedPublicationInstallPending) {
			resultErr = filedecision.WithKind(resultErr, filedecision.RecoveryRequired)
		}
	}()
	if err != nil {
		return errors.Join(persistence.ErrPreparedPublicationInstallPending, err)
	}
	if alreadyMoved && pending == uuid.Nil {
		return river.JobCancel(errors.Join(persistence.ErrPreparedPublicationInstallPending,
			errors.New("prepared publication is missing from staging without an install permit; inspect the retained target")))
	}
	guardedMetadata := refresh && input.ProviderTags.Refresh.MetadataRequestID != uuid.Nil
	guardedMove := guardedMetadata && !samePath
	guardedMB := guardedMetadata && input.ProviderTags.Refresh.LocalEditionID == uuid.Nil
	freshMBMove := guardedMB && guardedMove && !alreadyMoved
	isParentCollision := func(err error) bool {
		return freshMBMove && (errors.Is(err, fs.ErrExist) || errors.Is(err, sourcefs.ErrLink) || errors.Is(err, sourcefs.ErrNotDirectory))
	}
	returnCandidate := func(cause error, reviewBlocked bool) error {
		retirer, ok := store.(interface {
			ReturnMetadataSourceCandidate(context.Context, persistence.PublicationDeliveryGuard, string, bool) error
		})
		if !ok || requiresRecovery {
			return cause
		}
		private, digest, err := observePublicationCandidate(ctx, work.dir, receipt.FileName, true)
		if err != nil || !matchesPreparedPublicationStamp(private, recorded) || digest != recorded.SHA256 {
			return errors.Join(cause, err, persistence.ErrPublicationAdmissionConflict)
		}
		if err := retirer.ReturnMetadataSourceCandidate(ctx, guard, receipt.InputsDigest, reviewBlocked); err != nil {
			return errors.Join(cause, err)
		}
		releaseWriter()
		if err := work.releaseInstallLease(); err != nil {
			return err
		}
		reportCompletedPublicationCleanup(ctx, "clean refused metadata move", guard, work.sweepSettledPublication(ctx, store, receipt.FileName, recorded))
		return nil
	}
	var parent sourcefs.OutputDirectory
	var chain []recoveryDirectory
	missingParent := false
	if !alreadyMoved {
		if pending != uuid.Nil {
			if err := executor.verifyPreparedPublicationRoot(ctx, root, outputPath); err != nil {
				return errors.Join(persistence.ErrPreparedPublicationInstallPending, err)
			}
			if err := verifyPreparedInstallDidNotRun(ctx, work, receipt, root, manifest.RelativePath, samePath, predecessorOwnership); err != nil {
				return river.JobCancel(errors.Join(persistence.ErrPreparedPublicationInstallPending, err))
			}
			if err := store.AbortUnstartedPreparedPublicationInstall(ctx, guard, pending); err != nil {
				return err
			}
			requiresRecovery = false
		}
		if attempt.ExecutionStart != nil {
			restarter, ok := store.(interface {
				CheckProjectedPublicationCandidateCurrent(context.Context, persistence.PublicationDeliveryGuard) (bool, error)
				RestartProjectedPublicationCandidate(context.Context, persistence.PublicationDeliveryGuard, string, persistence.RiverInserter) (bool, error)
			})
			if !ok {
				return errors.New("projected publication candidate revalidation is unavailable")
			}
			current, err := restarter.CheckProjectedPublicationCandidateCurrent(ctx, guard)
			if err != nil {
				return err
			}
			if !current {
				privateInfo, digest, err := observePublicationCandidate(ctx, work.dir, receipt.FileName, true)
				if err != nil {
					return err
				}
				if !matchesPreparedPublicationStamp(privateInfo, recorded) || digest != recorded.SHA256 {
					return river.JobCancel(errors.New("stale publication candidate no longer matches its private receipt"))
				}
				restarted, err := restarter.RestartProjectedPublicationCandidate(ctx, guard, receipt.InputsDigest, executor.candidateJobs)
				if err != nil {
					return err
				}
				if !restarted {
					return persistence.ErrPublicationAdmissionConflict
				}
				releaseWriter()
				if err := work.releaseInstallLease(); err != nil {
					return err
				}
				if err := work.sweepSettledPublication(ctx, store, receipt.FileName, recorded); err != nil {
					slog.WarnContext(ctx, "clean superseded publication staging", "operation_id", guard.OperationID,
						"job_id", guard.RiverJobID, "attempt", guard.RiverAttempt, "stage", "cleaning_up", "reason", "staging_cleanup_failed")
				}
				return nil
			}
		}
		if !refresh && input.AudioUpgrade == nil {
			current, err := store.CheckFirstPublicationCandidateCurrent(ctx, guard)
			if err != nil {
				return err
			}
			if !current {
				if restarter, ok := store.(interface {
					RestartCurrentFirstCandidate(context.Context, persistence.PublicationDeliveryGuard, string, persistence.RiverInserter) (bool, error)
				}); ok && attempt.CurrentFirstScope != nil {
					privateInfo, digest, err := observePublicationCandidate(ctx, work.dir, receipt.FileName, true)
					if err != nil {
						return err
					}
					if !matchesPreparedPublicationStamp(privateInfo, recorded) || digest != recorded.SHA256 {
						return river.JobCancel(errors.New("stale publication candidate no longer matches its private receipt"))
					}
					restarted, err := restarter.RestartCurrentFirstCandidate(ctx, guard, receipt.InputsDigest, executor.candidateJobs)
					if err != nil {
						return err
					}
					if restarted {
						releaseWriter()
						if err := work.releaseInstallLease(); err != nil {
							return err
						}
						if cleanupErr := work.sweepSettledPublication(ctx, store, receipt.FileName, recorded); cleanupErr != nil {
							slog.WarnContext(ctx, "clean superseded publication staging", "operation_id", guard.OperationID,
								"job_id", guard.RiverJobID, "attempt", guard.RiverAttempt, "stage", "cleaning_up", "reason", "staging_cleanup_failed")
						}
						return nil
					}
				}
				return river.JobCancel(persistence.ErrPublicationAdmissionConflict)
			}
		}
		if input.Audio != nil {
			if _, err := executor.openSimpleAudioSource(ctx, guard, *input.Audio); err != nil {
				return err
			}
		}
		// A fresh MusicBrainz move may still be refused by album review at Begin.
		createdParent, err := walkPublicationTargetParent(ctx, root, manifest.RelativePath, nodes, !freshMBMove)
		if err != nil {
			if guardedMove {
				return returnCandidate(err, false)
			}
			return err
		}
		missingParent = createdParent == nil
		if !missingParent && createdParent != root {
			if err := createdParent.Close(); err != nil {
				return err
			}
		}
	}
	if !missingParent {
		parent, chain, err = openExistingPublicationParent(ctx, root, manifest.RelativePath)
		if err != nil {
			if isParentCollision(err) {
				return returnCandidate(err, false)
			}
			if alreadyMoved && errors.Is(err, fs.ErrNotExist) {
				return river.JobCancel(errors.Join(persistence.ErrPreparedPublicationInstallPending,
					errors.New("prepared publication is missing from staging and the reserved target")))
			}
			return err
		}
		defer closeOutputChain(chain)
	}
	targetName := path.Base(manifest.RelativePath)
	candidateParent, candidateName := work.dir, receipt.FileName
	if alreadyMoved {
		// The original private leaf is gone. Inspect only the reserved final
		// path, without creating parents or treating another name as evidence.
		candidateParent, candidateName = parent, targetName
		var digest string
		info, digest, err = observePublicationCandidate(ctx, parent, targetName, true)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, sourcefs.ErrNotRegular) || errors.Is(err, sourcefs.ErrLink) {
				return river.JobCancel(errors.Join(persistence.ErrPreparedPublicationInstallPending,
					fmt.Errorf("prepared publication is missing and the reserved target cannot be recovered: %w", err)))
			}
			return errors.Join(persistence.ErrPreparedPublicationInstallPending, fmt.Errorf("read reserved publication target for settlement: %w", err))
		}
		if !matchesPreparedPublicationStamp(info, recorded) || digest != recorded.SHA256 {
			return river.JobCancel(errors.Join(persistence.ErrPreparedPublicationInstallPending,
				errors.New("reserved target does not match the prepared file; inspect the target before retrying")))
		}
	} else if !matchesPreparedPublicationStamp(info, recorded) {
		return filedecision.WithKind(errors.New("publication installation candidate does not match the prepared file"), filedecision.RefusedBeforeMutation)
	}
	var mutation sourcefs.OutputMutation
	var replacer sourcefs.OutputAtomicReplace
	if !alreadyMoved && !missingParent {
		// Do not preflight a rename for read-only recovery.
		if samePath {
			replacer, ok = parent.(sourcefs.OutputAtomicReplace)
			if !ok {
				return filedecision.WithKind(errors.New("native atomic publication replacement is unavailable"), filedecision.RefusedBeforeMutation)
			}
		} else {
			mutation, ok = parent.(sourcefs.OutputMutation)
			if !ok {
				return filedecision.WithKind(errors.New("native publication installation is unavailable"), filedecision.RefusedBeforeMutation)
			}
		}
	}
	result := receipt.Result
	result.PreparedCandidateRecovery = alreadyMoved
	var oldInfo fs.FileInfo
	var oldParent sourcefs.OutputDirectory
	var oldChain []recoveryDirectory
	if predecessorPath != "" && (!alreadyMoved || !samePath) {
		oldPath := predecessorPath
		oldParent, oldChain, err = openExistingPublicationParent(ctx, root, oldPath)
		if err != nil {
			return err
		}
		defer closeOutputChain(oldChain)
		oldInfo, err = readPreparedPublicationPredecessor(ctx, oldParent, path.Base(oldPath), predecessorOwnership)
		if err != nil {
			return err
		}
		if !samePath {
			previous, readErr := executor.repository.ReadPublicationObsoleteOutputCandidate(ctx, guard, manifest.RelativePath)
			if readErr != nil || previous == nil || previous.Publication.RelativePath != oldPath {
				return errors.Join(readErr, persistence.ErrPublicationAdmissionConflict)
			}
			result.ObsoleteOutputCleanup, err = captureObsoletePublicationOutput(ctx, root, outputPath, previous.Publication, previous.NamespaceClaimID)
			if err != nil {
				return err
			}
		}
	}
	if !missingParent {
		if err := syncPublicationPinnedAncestors(ctx, chain); err != nil {
			return err
		}
	}
	committed, err := store.InstallPreparedPublicationCandidate(ctx, guard, result, func(ctx context.Context) (nativeErr error) {
		// Only a known parent collision before rename or an explicit native
		// refusal can release this permit. Never infer refusal from a flush
		// or readback error.
		allowRefusal := false
		defer func() {
			if !allowRefusal && filedecision.KindOf(nativeErr) == filedecision.RefusedBeforeMutation {
				nativeErr = filedecision.WithKind(nativeErr, filedecision.RecoveryRequired)
			}
		}()
		parentFailure := func(err error) error {
			if isParentCollision(err) {
				allowRefusal = true
				return filedecision.WithKind(err, filedecision.RefusedBeforeMutation)
			}
			return err
		}
		if missingParent {
			created, err := openPublicationTargetParent(ctx, root, manifest.RelativePath, nodes)
			if err != nil {
				return parentFailure(err)
			}
			if created != root {
				if err := created.Close(); err != nil {
					return err
				}
			}
			parent, chain, err = openExistingPublicationParent(ctx, root, manifest.RelativePath)
			if err != nil {
				return parentFailure(err)
			}
			defer closeOutputChain(chain)
			mutation, ok = parent.(sourcefs.OutputMutation)
			if !ok {
				allowRefusal = true
				return filedecision.WithKind(errors.New("native publication installation is unavailable"), filedecision.RefusedBeforeMutation)
			}
			if err := syncPublicationPinnedAncestors(ctx, chain); err != nil {
				return err
			}
		}
		if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
			return parentFailure(err)
		}
		if err := work.verify(ctx); err != nil {
			return err
		}
		if err := verifyPublicationCandidateDigest(ctx, candidateParent, candidateName, info, recorded.SHA256); err != nil {
			return err
		}
		if alreadyMoved {
			// Recheck both sides while holding the result authority. Recovery
			// only settles the result; it never renames or overwrites a file.
			_, _, err := observePublicationCandidate(ctx, work.dir, receipt.FileName, false)
			if !errors.Is(err, fs.ErrNotExist) {
				return errors.Join(err, errors.New("publication recovery candidate unexpectedly exists"))
			}
		}
		// The durable permit holds installation authority, but an external
		// writer may have changed the source since its earlier inspection.
		if audio := input.Audio; audio != nil && !alreadyMoved {
			if _, err := resolveSimpleAudioSourcePath(ctx, audio.ConfiguredRootPath, audio.RelativePath, audio.SizeBytes, audio.MTime); err != nil {
				return err
			}
		}
		if oldInfo != nil {
			if err := verifyPublicationParentChain(ctx, root, oldChain); err != nil {
				return err
			}
			current, err := readPreparedPublicationPredecessor(ctx, oldParent, path.Base(predecessorPath), predecessorOwnership)
			if err != nil || !samePublicationCandidateMeasurement(oldInfo, current) {
				return errors.Join(err, errors.New("current publication changed before settlement"))
			}
			// A recorded checksum is part of the authority for a fresh mutation.
			// Do not introduce a checksum requirement for stamp-only witnesses or
			// change the recovery decision for a candidate that has already moved.
			if !alreadyMoved && predecessorOwnership.SHA256 != "" {
				if err := verifySimplePublicationCandidateProof(ctx, oldParent, path.Base(predecessorPath), predecessorOwnership); err != nil {
					return fmt.Errorf("current publication checksum changed before replacement: %w", err)
				}
			}
		}
		if err := executor.verifyPreparedPublicationRoot(ctx, root, outputPath); err != nil {
			return err
		}
		if alreadyMoved {
			// The interrupted delivery may not have flushed the rename. Do not
			// settle the exact permit until both directory entries are durable.
			if err := syncPublicationChangedDirectories(ctx, work.dir, chain); err != nil {
				return err
			}
			return executor.verifyPreparedPublicationReadback(ctx, root, outputPath, manifest.RelativePath, recorded)
		}
		if samePath {
			if err := replacer.AtomicReplaceExisting(ctx, work.dir, receipt.FileName, info, targetName, oldInfo); err != nil {
				allowRefusal = true
				return publicationNativeInstallFailure("replace current publication with prepared candidate", err, false)
			}
		} else if err := mutation.RenameNoReplace(ctx, work.dir, receipt.FileName, parent, targetName); err != nil {
			allowRefusal = true
			return publicationNativeInstallFailure("install prepared publication without replacing the target", err, errors.Is(err, fs.ErrExist))
		}
		requiresRecovery = true
		// Once the native mutation has happened, finish the version and
		// durability checks even if River cancels this delivery. PostgreSQL may
		// still roll back; a later delivery can settle the exact reserved
		// tuple from this receipt if the private candidate is gone.
		nativeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := syncPublicationChangedDirectories(nativeCtx, work.dir, chain); err != nil {
			return err
		}
		// Read back the reserved target before committing the recorded version.
		if err := verifyPublicationCandidateDigest(nativeCtx, parent, targetName, info, recorded.SHA256); err != nil {
			return err
		}
		return executor.verifyPreparedPublicationReadback(nativeCtx, root, outputPath, manifest.RelativePath, recorded)
	})
	if err != nil || !committed {
		reviewBlocked := guardedMB && errors.Is(err, persistence.ErrMetadataSourceAlbumReview)
		moveRefused := guardedMove && (errors.Is(err, persistence.ErrPublicationAdmissionConflict) || filedecision.KindOf(err) == filedecision.RefusedBeforeMutation)
		if (reviewBlocked || moveRefused) && !requiresRecovery && !errors.Is(err, persistence.ErrPreparedPublicationInstallPending) {
			return returnCandidate(err, reviewBlocked)
		}
		if err == nil && alreadyMoved {
			return river.JobCancel(errors.Join(persistence.ErrPreparedPublicationInstallPending,
				errors.New("publication recovery authority changed; inspect the reserved target before starting another publication")))
		}
		if !requiresRecovery && filedecision.KindOf(err) == 0 && errors.Is(err, persistence.ErrPublicationProjectionBusy) {
			err = filedecision.WithKind(err, filedecision.TemporaryFailure)
		}
		return errors.Join(err, errors.New("prepared publication result was not committed"))
	}
	releaseWriter()
	// Release the install lease before requesting fenced cleanup. A blocked
	// workspace is left for the janitor; cleanup cannot fail this publication.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := work.releaseInstallLease(); err != nil {
		reportCompletedPublicationCleanup(cleanupCtx, "close prepared publication lease", guard, err)
		return nil
	}
	reportCompletedPublicationCleanup(cleanupCtx, "clean committed publication staging", guard, work.sweepCommittedPublication(cleanupCtx, store))
	return nil
}

func (executor *PublicationExecutor) verifyPreparedPublicationRoot(ctx context.Context, root sourcefs.OutputDirectory, outputPath string) error {
	configuredPath, configured, err := executor.registry.GetOutputDirectory(ctx)
	if err != nil || !configured || filepath.Clean(configuredPath) != filepath.Clean(outputPath) {
		return errors.Join(persistence.ErrPublicationAdmissionConflict, err)
	}
	return root.Verify(ctx)
}

func (executor *PublicationExecutor) verifyPreparedPublicationReadback(
	ctx context.Context, root sourcefs.OutputDirectory, outputPath, target string, recorded persistence.PublicationFileIdentity,
) error {
	if err := executor.verifyPreparedPublicationRoot(ctx, root, outputPath); err != nil {
		return err
	}
	return verifyPublicationTargetAtAuthorizedPath(ctx, outputPath, target, recorded)
}

// Open the same private lease used by preparation and staging cleanup before
// claiming delivery. A concurrent process must not replace the live claim.
func openPreparedInstall(ctx context.Context, root sourcefs.OutputDirectory, outputPath string, receipt *persistence.PublicationPreparedCandidate) (_ *publicationStagingCandidate, resultErr error) {
	if receipt.OutputPath != filepath.Clean(outputPath) {
		return nil, errors.New("publication output path changed after preparation")
	}
	staging, err := openPublicationStaging(ctx, root, outputPath, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, river.JobCancel(errors.New("publication staging tree is missing; inspect the reserved target and restore the staging tree before retrying"))
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, staging.close())
		}
	}()
	work, err := staging.openCandidate(ctx, receipt.DirectoryName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, river.JobCancel(errors.New("publication staging directory is missing; inspect the reserved target and restore its staging directory before retrying"))
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, work.releaseInstallLease(), work.dir.Close())
		}
	}()
	if err := work.verify(ctx); err != nil {
		return nil, err
	}
	files, err := work.readFiles(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(files, func(entry sourcefs.Entry) bool {
		return entry.Name == publicationStagingWriterLock && entry.Kind == sourcefs.KindRegular
	}) {
		return nil, river.JobCancel(errors.New("prepared publication staging writer lease is missing"))
	}
	work.installLease, err = tools.TryExistingPublicationStagingLease(ctx, work.dir, publicationStagingWriterLock)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, river.JobCancel(errors.New("prepared publication staging writer lease is missing"))
	}
	if err != nil {
		return nil, err
	}
	if work.installLease == nil {
		return nil, filedecision.WithKind(errors.Join(ErrPublicationStagingWriterBusy, ErrPublicationStagingBusy, river.JobSnooze(time.Second)), filedecision.Wait)
	}
	if err := work.verify(ctx); err != nil {
		return nil, err
	}
	if _, err := publicationWriterLeaseInfo(ctx, work.installLease); err != nil {
		return nil, err
	}
	return work, nil
}

func (work *publicationStagingCandidate) releaseInstallLease() error {
	if work.installLease == nil {
		return nil
	}
	err := work.installLease.Close()
	work.installLease = nil
	return err
}

// A retry may clear an interrupted permit only if the entire private candidate
// still exists and the destination is absent or exactly its old version.
func verifyPreparedInstallDidNotRun(ctx context.Context, work *publicationStagingCandidate, receipt *persistence.PublicationPreparedCandidate,
	root sourcefs.OutputDirectory, target string, samePath bool, predecessor persistence.PublicationFileIdentity) error {
	staged, digest, err := observePublicationCandidate(ctx, work.dir, receipt.FileName, true)
	installed := receipt.Result.InstalledOwnership.Identity
	if err != nil || !matchesPreparedPublicationStamp(staged, installed) || digest != installed.SHA256 {
		return errors.Join(err, errors.New("private publication candidate does not match the permit"))
	}
	parent, chain, err := openExistingPublicationParent(ctx, root, target)
	if !samePath && errors.Is(err, fs.ErrNotExist) {
		return work.verify(ctx)
	}
	if err != nil {
		return err
	}
	defer closeOutputChain(chain)
	checkDigest := samePath && predecessor.SHA256 != ""
	old, digest, err := observePublicationCandidate(ctx, parent, path.Base(target), checkDigest)
	if samePath {
		if err != nil || !matchesPreparedPublicationStamp(old, predecessor) || (checkDigest && digest != predecessor.SHA256) {
			return errors.Join(err, errors.New("destination no longer matches the original publication"))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(err, errors.New("destination is occupied"))
	}
	return errors.Join(work.verify(ctx), verifyPublicationParentChain(ctx, root, chain))
}

func observePublicationCandidate(ctx context.Context, dir sourcefs.OutputDirectory, name string, hash bool) (
	_ fs.FileInfo, _ string, resultErr error,
) {
	mutation, ok := dir.(sourcefs.OutputMutation)
	if !ok {
		return nil, "", errors.New("native publication candidate inspection is unavailable")
	}
	file, err := mutation.OpenExistingRegular(ctx, name)
	if err != nil {
		return nil, "", err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	info, err := file.Stat(ctx)
	if err != nil || !hash {
		return info, "", err
	}
	if info.Size() > publicationStagingFinalBytes {
		return nil, "", errors.New("publication candidate exceeds the preparation size limit")
	}
	digest, err := digestObservedPublicationFile(ctx, file)
	if err != nil {
		return nil, "", err
	}
	after, err := file.Stat(ctx)
	if err != nil || !samePublicationCandidateMeasurement(info, after) {
		return nil, "", errors.Join(err, errors.New("publication candidate changed during checksum verification"))
	}
	return after, digest, nil
}

func matchesPreparedPublicationStamp(info fs.FileInfo, stamp persistence.PublicationFileIdentity) bool {
	return info != nil && info.Mode().IsRegular() && stamp.SizeBytes != nil && stamp.MTime != nil &&
		fileversion.Same(info.Size(), info.ModTime(), *stamp.SizeBytes, time.UnixMicro(*stamp.MTime))
}

// Equal versions cannot distinguish a same-path candidate from its predecessor,
// even if the receipts also record different digests.
func sameRecordedPublicationVersion(a, b persistence.PublicationFileIdentity) bool {
	return a.SizeBytes != nil && a.MTime != nil && b.SizeBytes != nil && b.MTime != nil &&
		fileversion.Same(*a.SizeBytes, time.UnixMicro(*a.MTime), *b.SizeBytes, time.UnixMicro(*b.MTime))
}

func readPreparedPublicationPredecessor(ctx context.Context, parent sourcefs.OutputDirectory, name string, ownership persistence.PublicationFileIdentity) (fs.FileInfo, error) {
	info, _, err := observePublicationCandidate(ctx, parent, name, false)
	if err != nil {
		return nil, fmt.Errorf("read current publication before replacement: %w", err)
	}
	if !matchesPreparedPublicationStamp(info, ownership) {
		return nil, errors.New("current publication file version changed before replacement")
	}
	return info, nil
}

func verifyPublicationCandidateMeasurement(ctx context.Context, dir sourcefs.OutputDirectory, name string, expected fs.FileInfo) error {
	actual, _, err := observePublicationCandidate(ctx, dir, name, false)
	if err != nil || !samePublicationCandidateMeasurement(expected, actual) {
		return errors.Join(err, errors.New("publication candidate changed before settlement"))
	}
	return nil
}

func samePublicationCandidateMeasurement(a, b fs.FileInfo) bool {
	return a != nil && b != nil && a.Mode().IsRegular() && b.Mode().IsRegular() &&
		fileversion.Same(a.Size(), a.ModTime(), b.Size(), b.ModTime())
}

func verifyPublicationCandidateDigest(ctx context.Context, dir sourcefs.OutputDirectory, name string, expected fs.FileInfo, sha256 string) error {
	actual, digest, err := observePublicationCandidate(ctx, dir, name, true)
	if err != nil || !samePublicationCandidateMeasurement(expected, actual) || digest != sha256 {
		return errors.Join(err, errors.New("publication file no longer matches the observed version and digest"))
	}
	return nil
}

// syncPublicationPinnedAncestors flushes the pinned destination ancestors that a
// rename into the destination parent cannot change (chain indexes len-2 down to
// 0). The destination parent itself gains the candidate entry and must still be
// flushed after the rename. Call this as soon as the chain is pinned, before rename.
func syncPublicationPinnedAncestors(ctx context.Context, chain []recoveryDirectory) error {
	for i := len(chain) - 2; i >= 0; i-- {
		if err := syncPublicationDirectories(ctx, chain[i].dir); err != nil {
			return err
		}
	}
	return nil
}

// syncPublicationChangedDirectories flushes the source directory that loses the
// candidate entry and the destination parent that gains it. Both change in the
// rename, so they must be flushed before settlement consumes the install permit.
func syncPublicationChangedDirectories(ctx context.Context, source sourcefs.OutputDirectory, chain []recoveryDirectory) error {
	if err := syncPublicationDirectories(ctx, source); err != nil {
		return err
	}
	return syncPublicationDirectories(ctx, chain[len(chain)-1].dir)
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
