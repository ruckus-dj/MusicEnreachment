package service

import (
	"context"
	"errors"
	"io/fs"
	"path"

	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// recoverCurrentPublicationNativeResult runs before replanning. Only the exact
// recorded candidate can be adopted; an exact unchanged predecessor is the
// only same-path result that permits work from a new snapshot.
func (executor *PublicationExecutor) recoverCurrentPublicationNativeResult(ctx context.Context, attempt *persistence.TrackPublicationAttempt,
	guard persistence.PublicationDeliveryGuard, outputRoot string, root sourcefs.OutputDirectory, move *persistence.MatchingRecheckPublicationMoveInput,
) (_ bool, resultErr error) {
	start := attempt.ExecutionStart
	if start == nil || start.NativeResult == nil {
		return false, nil
	}
	defer func() {
		resultErr = filedecision.WithKind(resultErr, filedecision.RecoveryRequired)
	}()
	result := *start.NativeResult
	target, _, err := publicationTarget(attempt.NamespaceManifest)
	if err != nil || target.RelativePath != result.Observation.RelativePath {
		return false, errors.Join(err, persistence.ErrPublicationAdmissionConflict)
	}
	var predecessor persistence.PublicationCurrentWitness
	switch {
	case move != nil:
		predecessor = move.Current
	case start.Inputs.ProviderTags != nil:
		predecessor = start.Inputs.ProviderTags.Current
	case start.Inputs.AudioUpgrade != nil:
		predecessor = start.Inputs.AudioUpgrade.Current
	default:
		return false, persistence.ErrPublicationAdmissionConflict
	}
	samePath := predecessor.RelativePath == target.RelativePath
	identity := result.InstalledOwnership.Identity
	if result.InstalledOwnership.Version != persistence.PublicationCurrentOwnershipVersion ||
		!validOrdinaryRecoveryIdentity(identity) ||
		result.Observation.PayloadSHA256 != identity.SHA256 ||
		!samePublicationOptionalInt64(result.Observation.Ownership.ExpectedSize, identity.SizeBytes) ||
		!samePublicationOptionalInt64(result.Observation.Ownership.ExpectedMTime, identity.MTime) {
		return false, persistence.ErrOrdinaryPublicationInstallPending
	}
	if samePath && sameRecordedPublicationVersion(identity, predecessor.Ownership) {
		return false, persistence.ErrPublicationAdmissionConflict
	}
	releaseWriter, err := executor.acquirePublicationWriter(ctx, attempt, start.Inputs, move)
	if err != nil {
		return false, err
	}
	defer releaseWriter()
	parent, chain, err := openExistingPublicationParent(ctx, root, target.RelativePath)
	if errors.Is(err, fs.ErrNotExist) && !samePath {
		return false, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	if err != nil {
		return false, err
	}
	defer closeOutputChain(chain)
	name := path.Base(target.RelativePath)
	info, digest, err := observeSimplePublicationCandidate(ctx, parent, name)
	if errors.Is(err, fs.ErrNotExist) && !samePath {
		return false, errors.Join(err, persistence.ErrOrdinaryPublicationInstallPending)
	}
	if err != nil {
		return false, err
	}
	if samePath && ordinaryFileMatches(info, digest, predecessor.Ownership) {
		return false, verifyOrdinaryInstallReadback(ctx, outputRoot, target.RelativePath, predecessor.Ownership)
	}
	if !ordinaryFileMatches(info, digest, identity) {
		return false, persistence.ErrPublicationAdmissionConflict
	}
	settlementCtx, cancel := ordinaryInstallSettlementContext(ctx)
	defer cancel()
	if err := verifyOrdinaryLegacyInstallReadback(settlementCtx, parent, outputRoot, target.RelativePath, identity); err != nil {
		return false, err
	}
	result.RecordedNativeRecovery = true
	committed, err := executor.repository.CommitPublicationResult(settlementCtx, guard, result)
	if err != nil || !committed {
		return false, errors.Join(err, persistence.ErrPublicationAdmissionConflict)
	}
	return true, nil
}
