package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type durableOrdinaryPublicationInstaller interface {
	BeginOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationInputs, persistence.OrdinaryPublicationInstallReceipt) (*persistence.OrdinaryPublicationInstallReceipt, error)
	PendingOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard) (*persistence.OrdinaryPublicationInstallReceipt, error)
	FinishOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) (bool, error)
	AbortUnstartedOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) error
	ReadOrdinaryPublicationInstallState(context.Context, persistence.PublicationDeliveryGuard, persistence.OrdinaryPublicationInstallReceipt) (persistence.OrdinaryPublicationInstallState, error)
}

var _ durableOrdinaryPublicationInstaller = (*persistence.SetupManagerRepository)(nil)

var errOrdinaryTargetOccupied = errors.New("publication destination is occupied")

func ordinaryInstallSettlementContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func beginOrdinaryInstall(ctx context.Context, installer durableOrdinaryPublicationInstaller, guard persistence.PublicationDeliveryGuard,
	input persistence.PublicationInputs, receipt persistence.OrdinaryPublicationInstallReceipt,
) (admitted *persistence.OrdinaryPublicationInstallReceipt, retain bool, err error) {
	admitted, err = installer.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
	if err == nil && admitted != nil && admitted.Token != uuid.Nil {
		receipt.Token = admitted.Token
		if persistence.SameOrdinaryPublicationInstallReceipt(receipt, *admitted) {
			return admitted, true, nil
		}
	}
	// A rediscovered permit is inspection evidence only, even when it
	// describes precisely the candidate this delivery just prepared.
	readCtx, cancel := ordinaryInstallSettlementContext(ctx)
	defer cancel()
	pending, readErr := installer.PendingOrdinaryPublicationInstall(readCtx, guard)
	if readErr == nil && pending == nil && errors.Is(err, persistence.ErrOrdinaryPublicationInstallNotAdmitted) {
		// Begin never issued native authority for this operation. With no
		// own receipt, the pending sentinels here are endpoint contention.
		switch {
		case errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending), errors.Is(err, persistence.ErrPreparedPublicationInstallPending):
			err = filedecision.WithKind(err, filedecision.Wait)
		case deliverydiagnostic.IsContentionSQLState(deliverydiagnostic.SQLStateOf(err)):
			err = filedecision.WithKind(err, filedecision.TemporaryFailure)
		}
		// Admission conflicts can also be stale delivery or namespace authority;
		// a definite rollback alone is not a deterministic file refusal.
		return nil, false, err
	}
	if readErr == nil && pending != nil {
		receipt.Token = pending.Token
		if pending.Token != uuid.Nil && persistence.SameOrdinaryPublicationInstallReceipt(receipt, *pending) {
			return nil, true, filedecision.WithKind(errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending), filedecision.RecoveryRequired)
		}
	}
	return nil, true, filedecision.WithKind(errors.Join(err, readErr, persistence.ErrOrdinaryPublicationInstallPending,
		errors.New("ordinary publication admission outcome could not be established")), filedecision.RecoveryRequired)
}

func settleOrdinaryInstall(ctx context.Context, installer durableOrdinaryPublicationInstaller, guard persistence.PublicationDeliveryGuard,
	receipt *persistence.OrdinaryPublicationInstallReceipt, want persistence.OrdinaryPublicationInstallState,
) error {
	var err error
	switch want {
	case persistence.OrdinaryPublicationInstallFinished:
		var ok bool
		ok, err = installer.FinishOrdinaryPublicationInstall(ctx, guard, receipt.Token)
		if err == nil && ok {
			return nil
		}
	case persistence.OrdinaryPublicationInstallAborted:
		err = installer.AbortUnstartedOrdinaryPublicationInstall(ctx, guard, receipt.Token)
		if err == nil {
			return nil
		}
	}
	// The write context may have timed out after commit. Reserve a separate
	// bounded readback so that expiration never means "rolled back".
	readCtx, cancel := ordinaryInstallSettlementContext(ctx)
	defer cancel()
	state, readErr := installer.ReadOrdinaryPublicationInstallState(readCtx, guard, *receipt)
	if readErr == nil && state == want {
		return nil
	}
	if readErr == nil && state == persistence.OrdinaryPublicationInstallPending {
		return errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	return errors.Join(err, readErr, persistence.ErrOrdinaryPublicationInstallPending,
		errors.New("ordinary publication settlement outcome could not be established"))
}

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

func validOrdinaryRecoveryIdentity(identity persistence.PublicationFileIdentity) bool {
	return identity.SizeBytes != nil && identity.MTime != nil &&
		(fileversion.Stamp{SizeBytes: *identity.SizeBytes, MTime: time.UnixMicro(*identity.MTime)}).Valid() &&
		validOrdinaryRecoveryDigest(identity.SHA256)
}

func validOrdinaryRecoveryDigest(digest string) bool {
	var decoded [sha256.Size]byte
	if len(digest) != hex.EncodedLen(len(decoded)) {
		return false
	}
	_, err := hex.Decode(decoded[:], []byte(digest))
	return err == nil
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
		return nil, filedecision.WithKind(persistence.ErrOrdinaryPublicationInstallPending, filedecision.RecoveryRequired)
	}
	work, err := openSimplePublicationStaging(ctx, root, outputPath, receipt.Result.Observation.RelativePath, simplePublicationStagingLocator{
		DirectoryName: simplePublicationStagingPrefix + receipt.StagingName,
		LeaseToken:    receipt.StagingLeaseToken, LeaseVersion: receipt.StagingLeaseVersion,
	})
	if err != nil {
		kind := filedecision.RecoveryRequired
		if errors.Is(err, errSimplePublicationStagingBusy) {
			kind = filedecision.Wait
		}
		return nil, filedecision.WithKind(errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending), kind)
	}
	return work, nil
}

func verifyOrdinaryRecoveryPaths(attempt *persistence.TrackPublicationAttempt, input persistence.PublicationInputs,
	move *persistence.MatchingRecheckPublicationMoveInput, receipt *persistence.OrdinaryPublicationInstallReceipt,
) (resultErr error) {
	defer func() {
		resultErr = filedecision.WithKind(resultErr, filedecision.RecoveryRequired)
	}()
	target, _, err := publicationTarget(attempt.NamespaceManifest)
	if err != nil || target.RelativePath != receipt.Result.Observation.RelativePath {
		return errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	_, current := publicationWriterPredecessor(attempt.PositionID, input, move)
	if receipt.PreviousOutput != nil &&
		(receipt.PreviousOutput.RelativePath != current.RelativePath || current.RelativePath == target.RelativePath) {
		return persistence.ErrOrdinaryPublicationInstallPending
	}
	if absent := receipt.Result.ObsoleteOutputAbsent; absent != nil &&
		(absent.RelativePath != current.RelativePath || current.RelativePath == target.RelativePath) {
		return persistence.ErrOrdinaryPublicationInstallPending
	}
	return nil
}

func verifyOrdinaryTargetAbsent(ctx context.Context, parent sourcefs.OutputDirectory, name string) error {
	mutation, ok := parent.(sourcefs.OutputMutation)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	file, err := mutation.OpenExistingRegular(ctx, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	occupied := (err == nil && file != nil) || ordinaryPublicationForeignEntry(err)
	if file != nil {
		err = errors.Join(err, file.Close())
	}
	if occupied {
		return errors.Join(errOrdinaryTargetOccupied, persistence.ErrPublicationAdmissionConflict, err)
	}
	return errors.Join(err, persistence.ErrPublicationAdmissionConflict)
}

func verifyOrdinaryInstallPredecessor(ctx context.Context, root sourcefs.OutputDirectory, receipt *persistence.OrdinaryPublicationInstallReceipt, verifyDigest bool) error {
	if old := receipt.PreviousOutput; old != nil {
		parent, chain, err := openExistingPublicationParent(ctx, root, old.RelativePath)
		if err != nil {
			return err
		}
		defer closeOutputChain(chain)
		if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
			return err
		}
		name := path.Base(old.RelativePath)
		if verifyDigest {
			return verifySimplePublicationCandidateProof(ctx, parent, name, old.Identity)
		}
		info, _, err := observePublicationCandidate(ctx, parent, name, false)
		if err != nil || !matchesOrdinaryPublicationVersion(info, old.Identity) {
			return errors.Join(err, persistence.ErrPublicationAdmissionConflict)
		}
		return nil
	}
	if old := receipt.Result.ObsoleteOutputAbsent; old != nil {
		parent, chain, err := openExistingPublicationParent(ctx, root, old.RelativePath)
		if errors.Is(err, fs.ErrNotExist) {
			return root.Verify(ctx)
		}
		if err != nil {
			return err
		}
		defer closeOutputChain(chain)
		if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
			return err
		}
		return verifyOrdinaryTargetAbsent(ctx, parent, path.Base(old.RelativePath))
	}
	return nil
}

// Read the destination through the currently configured path, not just the
// pinned directory used for mutation. Ordinary files have no staging size cap.
func verifyOrdinaryInstallReadback(ctx context.Context, outputRoot, relative string, expected persistence.PublicationFileIdentity) error {
	return withOrdinaryInstallReadbackRoot(ctx, outputRoot, func(root sourcefs.OutputDirectory) error {
		return verifyOrdinaryInstallReadbackAtRoot(ctx, root, relative, expected)
	})
}

func withOrdinaryInstallReadbackRoot(ctx context.Context, outputRoot string, verify func(sourcefs.OutputDirectory) error) (resultErr error) {
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, outputRoot)
	if err != nil {
		return fmt.Errorf("reopen configured publication root: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	return verify(root)
}

func verifyOrdinaryInstallReadbackAtRoot(ctx context.Context, root sourcefs.OutputDirectory, relative string, expected persistence.PublicationFileIdentity) error {
	parent, chain, err := openExistingPublicationParent(ctx, root, relative)
	if err != nil {
		return fmt.Errorf("reopen authorized publication parent: %w", err)
	}
	defer closeOutputChain(chain)
	if err := verifyInstalledSimplePublicationVersion(ctx, parent, path.Base(relative), expected); err != nil {
		return err
	}
	return verifyPublicationParentChain(ctx, root, chain)
}

func verifyOrdinaryLegacyInstallReadback(ctx context.Context, parent sourcefs.OutputDirectory, outputRoot, relative string,
	expected persistence.PublicationFileIdentity,
) error {
	if err := syncPublicationDirectories(ctx, parent); err != nil {
		return err
	}
	return verifyOrdinaryInstallReadback(ctx, outputRoot, relative, expected)
}

func recoverOrdinaryInstall(
	ctx context.Context, installer durableOrdinaryPublicationInstaller, guard persistence.PublicationDeliveryGuard,
	work *simplePublicationStaging, receipt *persistence.OrdinaryPublicationInstallReceipt,
) (_ bool, resultErr error) {
	defer func() {
		resultErr = filedecision.WithKind(resultErr, filedecision.RecoveryRequired)
	}()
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
		if err := finishVerifiedOrdinaryInstall(ctx, installer, guard, work, receipt); err != nil {
			return false, err
		}
		// The receipt's payload evidence remains in the workspace journal.
		// Release the lease on return; cleanup must not bypass that journal.
		return true, nil
	}
	previous := receipt.PreviousTarget
	unchanged := previous == nil && errors.Is(targetErr, errSimplePublicationCandidateAbsent) ||
		previous != nil && targetErr == nil && ordinaryFileMatches(target, targetDigest, previous.Identity)
	if privateErr != nil || !ordinaryFileMatches(private, privateDigest, want) || !unchanged {
		return false, errors.Join(privateErr, targetErr, persistence.ErrOrdinaryPublicationInstallPending)
	}
	settlementCtx, cancel := ordinaryInstallSettlementContext(ctx)
	defer cancel()
	if err := verifyOrdinaryUnusedReadback(settlementCtx, work, receipt); err != nil {
		return false, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	if err := settleOrdinaryInstall(settlementCtx, installer, guard, receipt, persistence.OrdinaryPublicationInstallAborted); err != nil {
		return false, err
	}
	return false, nil
}

// finishFreshOrdinaryInstall consumes newly admitted authority once, under the
// destination writer keys and staging lease. Recovery must not call it.
func finishFreshOrdinaryInstall(ctx context.Context, installer durableOrdinaryPublicationInstaller, guard persistence.PublicationDeliveryGuard,
	work *simplePublicationStaging, receipt *persistence.OrdinaryPublicationInstallReceipt, noReplace bool, install func() error,
) error {
	if receipt.Token == uuid.Nil || receipt.Token != guard.OrdinaryInstallLeaseToken {
		return filedecision.WithKind(persistence.ErrOrdinaryPublicationInstallPending, filedecision.RecoveryRequired)
	}
	if err := install(); err != nil {
		action := "atomically replace current publication"
		if noReplace {
			action = "install publication without replacement"
		}
		failure := publicationNativeInstallFailure(action, err, noReplace && errors.Is(err, fs.ErrExist))
		if filedecision.KindOf(failure) != filedecision.RefusedBeforeMutation {
			return failure
		}
		settlementCtx, cancel := ordinaryInstallSettlementContext(ctx)
		defer cancel()
		if err := settleOrdinaryInstall(settlementCtx, installer, guard, receipt, persistence.OrdinaryPublicationInstallAborted); err != nil {
			return filedecision.WithKind(errors.Join(failure, err), filedecision.RecoveryRequired)
		}
		// The native operation did not expose the candidate, and this exact
		// permit was durably aborted. The workspace journal still owns cleanup.
		return failure
	}
	return finishVerifiedOrdinaryInstall(ctx, installer, guard, work, receipt)
}

func finishVerifiedOrdinaryInstall(ctx context.Context, installer durableOrdinaryPublicationInstaller, guard persistence.PublicationDeliveryGuard,
	work *simplePublicationStaging, receipt *persistence.OrdinaryPublicationInstallReceipt,
) (resultErr error) {
	defer func() {
		resultErr = filedecision.WithKind(resultErr, filedecision.RecoveryRequired)
	}()
	// Native exposure may have succeeded immediately before cancellation.
	// Sync, configured-path readback and settlement must run without it.
	ctx, cancel := ordinaryInstallSettlementContext(ctx)
	defer cancel()
	if err := syncPublicationChangedDirectories(ctx, work.dir, work.chain); err != nil {
		return errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	if err := work.verify(ctx); err != nil {
		return errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	err := withOrdinaryInstallReadbackRoot(ctx, work.outputRoot, func(root sourcefs.OutputDirectory) error {
		if err := verifyOrdinaryInstallPredecessor(ctx, root, receipt, true); err != nil {
			return err
		}
		return verifyOrdinaryInstallReadbackAtRoot(ctx, root, receipt.Result.Observation.RelativePath, receipt.Result.InstalledOwnership.Identity)
	})
	if err != nil {
		return ordinaryInstallVersionFailure(errors.Join(persistence.ErrOrdinaryPublicationInstallPending, err))
	}
	return settleOrdinaryInstall(ctx, installer, guard, receipt, persistence.OrdinaryPublicationInstallFinished)
}

func verifyOrdinaryUnusedReadback(ctx context.Context, work *simplePublicationStaging, receipt *persistence.OrdinaryPublicationInstallReceipt) (resultErr error) {
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, work.outputRoot)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	relative := receipt.Result.Observation.RelativePath
	parent, chain, err := openExistingPublicationParent(ctx, root, relative)
	if err != nil {
		return err
	}
	defer closeOutputChain(chain)
	dir, err := openExistingPublicationStagingDir(ctx, parent, work.locator.DirectoryName)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
	mutation, ok := dir.(sourcefs.OutputMutation)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	marker, err := mutation.OpenExistingRegular(ctx, publicationStagingWriterLock)
	if err != nil {
		return err
	}
	_, err = work.verifyLeaseMarker(ctx, marker)
	if err := errors.Join(err, marker.Close()); err != nil {
		return err
	}
	name := path.Base(relative)
	if err := verifySimplePublicationCandidateProof(ctx, dir, name, receipt.Result.InstalledOwnership.Identity); err != nil {
		return err
	}
	if err := verifyOrdinaryInstallPredecessor(ctx, root, receipt, true); err != nil {
		return err
	}
	if previous := receipt.PreviousTarget; previous != nil {
		return verifySimplePublicationCandidateProof(ctx, parent, name, previous.Identity)
	}
	return verifyOrdinaryTargetAbsent(ctx, parent, name)
}
