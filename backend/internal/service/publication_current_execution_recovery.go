package service

import (
	"context"
	"errors"
	"io/fs"
	"path"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// recoverCurrentPublicationNativeResult runs before replanning. Only the exact
// recorded candidate can be adopted; the same predecessor or a free destination
// instead permits work from a new snapshot.
func (executor *PublicationExecutor) recoverCurrentPublicationNativeResult(ctx context.Context, attempt *persistence.TrackPublicationAttempt,
	guard persistence.PublicationDeliveryGuard, root sourcefs.OutputDirectory, move *persistence.MatchingRecheckPublicationMoveInput,
) (bool, error) {
	start := attempt.ExecutionStart
	if start == nil || start.NativeResult == nil {
		return false, nil
	}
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
	if samePath && sameRecordedPublicationVersion(identity, predecessor.Ownership) {
		return false, persistence.ErrPublicationAdmissionConflict
	}
	parent, chain, err := openExistingPublicationParent(ctx, root, target.RelativePath)
	if errors.Is(err, fs.ErrNotExist) && !samePath {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer closeOutputChain(chain)
	name := path.Base(target.RelativePath)
	info, digest, err := observePublicationCandidate(ctx, parent, name, true)
	if errors.Is(err, fs.ErrNotExist) && !samePath {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if samePath && matchesPreparedPublicationStamp(info, predecessor.Ownership) && digest == predecessor.Ownership.SHA256 {
		return false, nil
	}
	if !matchesPreparedPublicationStamp(info, identity) || digest != identity.SHA256 {
		return false, persistence.ErrPublicationAdmissionConflict
	}
	releaseWriter, err := executor.acquirePublicationWriter(ctx, attempt, start.Inputs, move)
	if err != nil {
		return false, err
	}
	defer releaseWriter()
	if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
		return false, err
	}
	if err := verifyPublicationCandidateDigest(ctx, parent, name, info, identity.SHA256); err != nil {
		return false, err
	}
	result.RecordedNativeRecovery = true
	committed, err := executor.repository.CommitPublicationResult(ctx, guard, result)
	if err != nil || !committed {
		return false, errors.Join(err, persistence.ErrPublicationAdmissionConflict)
	}
	return true, nil
}
