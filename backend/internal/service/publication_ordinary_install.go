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
	currentInfo fs.FileInfo, previousPath string,
	replaceInspected bool,
) (persistence.OrdinaryPublicationInstallReceipt, error) {
	if err := work.verify(ctx); err != nil {
		return persistence.OrdinaryPublicationInstallReceipt{}, err
	}
	receipt := persistence.OrdinaryPublicationInstallReceipt{
		Result: result, StagingName: strings.TrimPrefix(work.locator.DirectoryName, simplePublicationStagingPrefix),
		OutputRoot: work.outputRoot, StagingLeaseToken: work.locator.LeaseToken, StagingLeaseVersion: work.locator.LeaseVersion,
		ReplaceInspectedSourceRepublish: replaceInspected,
	}
	target := result.Observation.RelativePath
	if currentInfo != nil {
		info, digest, err := observeSimplePublicationCandidate(ctx, work.parent, path.Base(target))
		if err != nil || !samePublicationCandidateMeasurement(currentInfo, info) {
			return receipt, errors.Join(err, persistence.ErrPublicationAdmissionConflict)
		}
		receipt.PreviousTarget = ordinaryFileMeasurement(target, info, digest)
	}
	if previousPath != "" && previousPath != target {
		parent, chain, err := openExistingPublicationParent(ctx, work.root, previousPath)
		if err != nil {
			return receipt, err
		}
		defer closeOutputChain(chain)
		info, digest, err := observeSimplePublicationCandidate(ctx, parent, path.Base(previousPath))
		if err != nil {
			return receipt, err
		}
		receipt.PreviousOutput = ordinaryFileMeasurement(previousPath, info, digest)
	}
	return receipt, nil
}

func ordinaryFileMeasurement(relative string, info fs.FileInfo, digest string) *persistence.OrdinaryPublicationFileMeasurement {
	size, modified := info.Size(), fileversion.NormalizeMTime(info.ModTime()).UnixMicro()
	return &persistence.OrdinaryPublicationFileMeasurement{
		RelativePath: relative,
		Identity:     persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &modified, SHA256: digest},
	}
}

func ordinaryFileMatches(info fs.FileInfo, digest string, expected persistence.PublicationFileIdentity) bool {
	return digest != "" && digest == expected.SHA256 && matchesOrdinaryPublicationVersion(info, expected)
}

func matchesOrdinaryPublicationVersion(info fs.FileInfo, expected persistence.PublicationFileIdentity) bool {
	if expected.SizeBytes == nil || expected.MTime == nil {
		return false
	}
	stamp := fileversion.Stamp{SizeBytes: *expected.SizeBytes, MTime: time.UnixMicro(*expected.MTime)}
	return stamp.Matches(info)
}

func indistinguishableOrdinaryInstall(receipt *persistence.OrdinaryPublicationInstallReceipt) bool {
	// PreviousOutput lives at another path and cannot be the old occupant of
	// the target. A digest does not break a version tie at the same path.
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
	if outputPath != receipt.OutputRoot {
		return nil, persistence.ErrOrdinaryPublicationInstallPending
	}
	work, err := openSimplePublicationStaging(ctx, root, outputPath, receipt.Result.Observation.RelativePath, simplePublicationStagingLocator{
		DirectoryName: simplePublicationStagingPrefix + receipt.StagingName,
		LeaseToken:    receipt.StagingLeaseToken, LeaseVersion: receipt.StagingLeaseVersion,
	})
	if err != nil {
		return nil, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	return work, nil
}

func recoverOrdinaryInstall(
	ctx context.Context, installer durableOrdinaryPublicationInstaller, guard persistence.PublicationDeliveryGuard,
	work *simplePublicationStaging, receipt *persistence.OrdinaryPublicationInstallReceipt,
) (bool, error) {
	if receipt.Token == uuid.Nil || guard.OrdinaryInstallLeaseToken != receipt.Token {
		return false, persistence.ErrOrdinaryPublicationInstallPending
	}
	if indistinguishableOrdinaryInstall(receipt) {
		return false, ordinaryInstallVersionFailure(persistence.ErrOrdinaryPublicationInstallPending)
	}
	name := path.Base(receipt.Result.Observation.RelativePath)
	if err := work.verify(ctx); err != nil {
		return false, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	private, privateDigest, privateErr := observeSimplePublicationCandidate(ctx, work.dir, name)
	target, targetDigest, targetErr := observeSimplePublicationCandidate(ctx, work.parent, name)
	want := receipt.Result.InstalledOwnership.Identity
	if errors.Is(privateErr, errSimplePublicationCandidateAbsent) && targetErr == nil &&
		ordinaryFileMatches(target, targetDigest, want) {
		if err := syncPublicationChangedDirectories(ctx, work.dir, work.chain); err != nil {
			return false, err
		}
		if err := work.verify(ctx); err != nil {
			return false, err
		}
		if err := verifySimplePublicationCandidateProof(ctx, work.parent, name, want); err != nil {
			return false, err
		}
		settled, err := installer.FinishOrdinaryPublicationInstall(ctx, guard, receipt.Token)
		if err != nil || !settled {
			return false, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
		}
		return true, cleanupRecoveredOrdinaryInstall(ctx, work, name, nil)
	}
	previous := receipt.PreviousTarget
	unchanged := previous == nil && errors.Is(targetErr, errSimplePublicationCandidateAbsent) ||
		previous != nil && targetErr == nil && ordinaryFileMatches(target, targetDigest, previous.Identity)
	if privateErr != nil || !ordinaryFileMatches(private, privateDigest, want) || !unchanged {
		return false, errors.Join(privateErr, targetErr, persistence.ErrOrdinaryPublicationInstallPending)
	}
	if err := installer.AbortUnstartedOrdinaryPublicationInstall(ctx, guard, receipt.Token); err != nil {
		return false, err
	}
	return false, cleanupRecoveredOrdinaryInstall(ctx, work, name, &want)
}

func cleanupRecoveredOrdinaryInstall(ctx context.Context, work *simplePublicationStaging, name string, expected *persistence.PublicationFileIdentity) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := work.cleanup(cleanupCtx, name, expected); err != nil {
		return fmt.Errorf("clean resolved publication staging: %w", err)
	}
	return nil
}
