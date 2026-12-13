package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type durableOrdinaryPublicationInstaller interface {
	BeginOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationInputs, persistence.OrdinaryPublicationInstallReceipt) (*persistence.OrdinaryPublicationInstallReceipt, error)
	PendingOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard) (*persistence.OrdinaryPublicationInstallReceipt, error)
	FinishOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) (bool, error)
	AbortUnstartedOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) error
}

var _ durableOrdinaryPublicationInstaller = (*persistence.SetupManagerRepository)(nil)

func makeOrdinaryInstallReceipt(
	ctx context.Context, work *simplePublicationStaging, result persistence.PublicationResult,
	staged sourcefs.StagedFileWitness, currentInfo fs.FileInfo, previousPath string,
	replaceInspected bool,
) (persistence.OrdinaryPublicationInstallReceipt, error) {
	rootID, err := work.root.Identity(ctx)
	if err != nil {
		return persistence.OrdinaryPublicationInstallReceipt{}, err
	}
	receipt := persistence.OrdinaryPublicationInstallReceipt{
		Result: result, StagingName: strings.TrimPrefix(work.locator.DirectoryName, simplePublicationStagingPrefix),
		StagedFile: staged, StagingLease: work.locator.LeaseWitness,
		RootIdentity: rootID, ParentIdentity: work.parentID, StagingIdentity: work.dirID,
		ReplaceInspectedSourceRepublish: replaceInspected,
	}
	target := result.Observation.RelativePath
	if currentInfo != nil {
		info, digest, witness, err := observeSimplePublicationCandidate(ctx, work.parent, path.Base(target))
		if err != nil || !samePublicationCandidateMeasurement(currentInfo, info) {
			return receipt, errors.Join(err, persistence.ErrPublicationAdmissionConflict)
		}
		receipt.PreviousTarget = ordinaryFileMeasurement(target, info, digest, witness)
	}
	if previousPath != "" && previousPath != target {
		parent, chain, err := openExistingPublicationParent(ctx, work.root, previousPath)
		if err != nil {
			return receipt, err
		}
		defer closeOutputChain(chain)
		info, digest, witness, err := observeSimplePublicationCandidate(ctx, parent, path.Base(previousPath))
		if err != nil {
			return receipt, err
		}
		receipt.PreviousOutput = ordinaryFileMeasurement(previousPath, info, digest, witness)
	}
	return receipt, nil
}

func ordinaryFileMeasurement(relative string, info fs.FileInfo, digest string, witness sourcefs.StagedFileWitness) *persistence.OrdinaryPublicationFileMeasurement {
	size, modified := info.Size(), fileversion.NormalizeMTime(info.ModTime()).UnixMicro()
	return &persistence.OrdinaryPublicationFileMeasurement{
		RelativePath: relative, Witness: witness,
		Identity: persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &modified, SHA256: digest},
	}
}

func ordinaryFileMatches(info fs.FileInfo, digest string, witness sourcefs.StagedFileWitness, expected persistence.PublicationFileIdentity, expectedWitness sourcefs.StagedFileWitness) bool {
	return witness == expectedWitness && matchesOrdinaryPublicationVersion(info, expected) && digest == expected.SHA256
}

func matchesOrdinaryPublicationVersion(info fs.FileInfo, expected persistence.PublicationFileIdentity) bool {
	return info != nil && info.Mode().IsRegular() && expected.SizeBytes != nil && expected.MTime != nil &&
		fileversion.Same(info.Size(), info.ModTime(), *expected.SizeBytes, time.UnixMicro(*expected.MTime))
}

func indistinguishableOrdinaryInstall(receipt *persistence.OrdinaryPublicationInstallReceipt) bool {
	// PreviousOutput lives at another path and cannot be the old occupant of
	// the target. Neither a digest nor a physical witness breaks a version tie.
	if receipt.PreviousTarget == nil {
		return false
	}
	previous := receipt.PreviousTarget.Identity
	candidate := receipt.Result.InstalledOwnership.Identity
	return previous.SizeBytes != nil && previous.MTime != nil && candidate.SizeBytes != nil && candidate.MTime != nil &&
		fileversion.Same(*previous.SizeBytes, time.UnixMicro(*previous.MTime), *candidate.SizeBytes, time.UnixMicro(*candidate.MTime))
}

func openOrdinaryInstallRecovery(
	ctx context.Context, root sourcefs.OutputDirectory, outputPath string, receipt *persistence.OrdinaryPublicationInstallReceipt,
) (*simplePublicationStaging, error) {
	id, err := root.Identity(ctx)
	if err != nil || id != receipt.RootIdentity {
		return nil, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	work, err := openSimplePublicationStaging(ctx, root, outputPath, receipt.Result.Observation.RelativePath, simplePublicationStagingLocator{
		DirectoryName: simplePublicationStagingPrefix + receipt.StagingName, LeaseWitness: receipt.StagingLease,
	})
	if err != nil {
		return nil, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	if work.parentID != receipt.ParentIdentity || work.dirID != receipt.StagingIdentity {
		return nil, errors.Join(work.close(), persistence.ErrOrdinaryPublicationInstallPending)
	}
	return work, nil
}

func recoverOrdinaryInstall(
	ctx context.Context, installer durableOrdinaryPublicationInstaller, guard persistence.PublicationDeliveryGuard,
	work *simplePublicationStaging, receipt *persistence.OrdinaryPublicationInstallReceipt,
) (bool, error) {
	if indistinguishableOrdinaryInstall(receipt) {
		return false, ordinaryInstallVersionFailure(persistence.ErrOrdinaryPublicationInstallPending)
	}
	name := path.Base(receipt.Result.Observation.RelativePath)
	if err := work.verify(ctx); err != nil {
		return false, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	private, privateDigest, privateWitness, privateErr := observeSimplePublicationCandidate(ctx, work.dir, name)
	target, targetDigest, targetWitness, targetErr := observeSimplePublicationCandidate(ctx, work.parent, name)
	want := receipt.Result.InstalledOwnership.Identity
	if errors.Is(privateErr, fs.ErrNotExist) && targetErr == nil &&
		ordinaryFileMatches(target, targetDigest, targetWitness, want, receipt.StagedFile) {
		if err := syncPublicationChangedDirectories(ctx, work.dir, work.chain); err != nil {
			return false, err
		}
		if err := work.verify(ctx); err != nil {
			return false, err
		}
		if err := verifyPublicationCandidateMeasurement(ctx, work.parent, name, target); err != nil {
			return false, err
		}
		settled, err := installer.FinishOrdinaryPublicationInstall(ctx, guard, receipt.Token)
		if err != nil || !settled {
			return false, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
		}
		return true, cleanupRecoveredOrdinaryInstall(ctx, work, name, nil)
	}
	previous := receipt.PreviousTarget
	unchanged := previous == nil && errors.Is(targetErr, fs.ErrNotExist) ||
		previous != nil && targetErr == nil && ordinaryFileMatches(target, targetDigest, targetWitness, previous.Identity, previous.Witness)
	if privateErr != nil || !ordinaryFileMatches(private, privateDigest, privateWitness, want, receipt.StagedFile) || !unchanged {
		return false, errors.Join(privateErr, targetErr, persistence.ErrOrdinaryPublicationInstallPending)
	}
	if err := installer.AbortUnstartedOrdinaryPublicationInstall(ctx, guard, receipt.Token); err != nil {
		return false, err
	}
	return false, cleanupRecoveredOrdinaryInstall(ctx, work, name, private)
}

func cleanupRecoveredOrdinaryInstall(ctx context.Context, work *simplePublicationStaging, name string, info fs.FileInfo) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := work.cleanup(cleanupCtx, name, info); err != nil {
		return fmt.Errorf("clean resolved publication staging: %w", err)
	}
	return nil
}
