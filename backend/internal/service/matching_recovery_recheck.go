package service

import (
	"context"
	"slices"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func (service *ProviderFetchService) recoverLocalSearch(
	ctx context.Context, scope *matchingLocalRecheckProviderScope,
	captures []persistence.IncomingGroupingCapture, members []persistence.MatchingAcquisitionCapturedMember,
	result *MatchingLocalRecheckMusicBrainzRetrieval,
) error {
	if len(result.Evidence) != 1 || len(result.Evidence[0].QueryKeys) != 1 {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	evidence := &result.Evidence[0]
	key := evidence.QueryKeys[0]
	discovery, deps, err := service.discoverRecovery(ctx, scope, captures, members, key, result.Discovery[key])
	if err != nil || discovery == nil {
		return err
	}
	result.Recovery = discovery
	result.CacheKeys = nil
	result.SearchKeys = nil
	result.Snapshot.SearchScores = nil
	result.CanonicalDependencies = deps
	evidence.QueryKeys = discovery.queryKeys()
	if discovery.Truncated || len(discovery.Shortlist) == 0 {
		// Incomplete discovery is not evidence for replacing an existing
		// Local assignment. Preserve the reason, not a fictional empty page.
		result.Reason = "recovery_no_candidates"
		if discovery.Truncated {
			result.Reason = "recovery_truncated"
		}
		return nil
	}
	snapshot, err := service.hydrateRecoveryShortlist(ctx, scope, discovery.Shortlist)
	if err != nil {
		return err
	}
	if !matchingLocalCanonicalRefsCompatible(deps, snapshot.CanonicalDependencies) {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	result.NoResult, result.Reason = false, ""
	result.Shortlist = discovery.Shortlist
	result.Snapshot = snapshot
	result.CanonicalScoringDependencies = snapshot.CanonicalDependencies
	for _, id := range discovery.Shortlist {
		result.CacheKeys = append(result.CacheKeys, "release-lookup:"+id)
	}
	evidence.ReleaseKeys = result.Shortlist
	evidence.HydrationKeys = result.CacheKeys
	return nil
}

func (d *recoveryDiscovery) queryKeys() []string {
	keys := make([]string, 0, len(d.Receipts))
	for _, receipt := range d.Receipts {
		keys = append(keys, receipt.Key)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

func validateRecoveryTarget(captures []persistence.IncomingGroupingCapture, d *recoveryDiscovery) error {
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	query := strings.TrimSpace(policy.PlanArtistQuery(tags))
	if query == "" || len(d.Receipts) < 2 || d.Receipts[0].Key != "artist-search:0:1:"+query {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	stages, err := recoveryStages(captures, tags)
	if err != nil || !policy.MatchRecoveryReceipts(stages, d.Receipts[1:]) {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	return nil
}

func validateRecoveryContinuation(result MatchingLocalRecheckRetrievalResult) error {
	d := result.Recovery
	if d.Version != policy.RecoveryPlanVersion || len(d.Receipts) < 2 || !strings.HasPrefix(d.Receipts[0].Key, "artist-search:0:1:") || len(result.Evidence) != 1 ||
		result.CanonicalDependencies == nil || len(result.SearchKeys) != 0 || len(result.SearchScores) != 0 ||
		len(d.Shortlist) > MatchingReleaseShortlistLimit || !slices.IsSorted(d.Shortlist) {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	evidence := result.Evidence[0]
	scope := result.CanonicalDependencies.Scope
	if !slices.Equal(evidence.QueryKeys, d.queryKeys()) || scope.ProviderSourceID != evidence.ProviderSourceID ||
		scope.ConfigurationIdentity != evidence.ConfigurationIdentity || !slices.Equal(result.CacheKeys, evidence.HydrationKeys) ||
		!slices.Equal(result.Shortlist, evidence.ReleaseKeys) {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	for i, receipt := range d.Receipts {
		if !receipt.Valid(i == 0) {
			return ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
	}
	if result.NoResult {
		validReason := d.Truncated && result.Reason == "recovery_truncated" ||
			!d.Truncated && len(d.Shortlist) == 0 && result.Reason == "recovery_no_candidates"
		if len(result.Shortlist) != 0 || len(result.CacheKeys) != 0 || !validReason {
			return ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
		return nil
	}
	if d.Truncated || len(d.Shortlist) == 0 || !slices.Equal(d.Shortlist, result.Shortlist) ||
		len(result.CacheKeys) != len(d.Shortlist) || !matchingLocalCanonicalRefsCompatible(result.CanonicalDependencies, result.CanonicalScoringDependencies) {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	for i, id := range d.Shortlist {
		if result.CacheKeys[i] != "release-lookup:"+id || i > 0 && id == d.Shortlist[i-1] {
			return ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
	}
	return nil
}

// Local comparison must cover the same files as the incumbent. Excluding
// the winner and solving once more detects ties without a second threshold.
func recoveryRecheckTied(ctx context.Context, target *persistence.MatchingLocalRecheckTarget,
	retrieval MatchingLocalRecheckMusicBrainzRetrieval, winner MatchingLayoutSelection,
) (bool, error) {
	if len(retrieval.Shortlist) < 2 {
		return false, nil
	}
	ids, snapshot := recoveryAlternatives(retrieval.Snapshot, winner.ReleaseID)
	other, err := CalculateMatchingLayoutStage(ctx, target.Captures, ids, snapshot, nil, nil, target.Threshold)
	if err != nil {
		return false, err
	}
	if other.Decision.Status == MatchingLayoutSelectionIndeterminate {
		return false, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	return RecoveryLayoutsTied(winner, other.Decision), nil
}

func recoveryAlternatives(original persistence.ProviderMatchingSnapshot, winner string) ([]string, persistence.ProviderMatchingSnapshot) {
	snapshot := original
	snapshot.Releases = nil
	var ids []string
	for _, release := range original.Releases {
		if release.ProviderKey != winner {
			snapshot.Releases = append(snapshot.Releases, release)
			ids = append(ids, release.ProviderKey)
		}
	}
	return ids, snapshot
}
