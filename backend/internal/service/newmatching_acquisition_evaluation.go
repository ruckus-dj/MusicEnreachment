package service

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// PrepareSealed evaluates the exact release graph and accepted response keys
// saved by the acquisition seal. It deliberately supplies no search keys, so
// the existing scoring kernel treats those factors as missing.
func (evaluator *MatchingEvaluationService) PrepareSealed(ctx context.Context, input persistence.MatchingAcquisitionEvaluationInput) (PreparedMatchingEvaluation, error) {
	return evaluator.prepareSealed(ctx, input, nil, nil, nil)
}

type matchingRunFenceReader interface {
	GetMatchingRunFence(context.Context, uuid.UUID) (persistence.MatchingRunFenceSnapshot, bool, error)
}

type matchingArtistSnapshotReader interface {
	GetAcceptedArtistMatchingSnapshot(context.Context, uuid.UUID, []string, []string) (persistence.ProviderMatchingSnapshot, error)
}

// The canonical variant authenticates the same run-owned receipts, but returns
// the selected graph and its canonical dependencies from one snapshot.
type matchingCanonicalArtistSnapshotReader interface {
	GetCanonicalAcceptedArtistMatchingSnapshot(context.Context, uuid.UUID, []string, []string) (persistence.ProviderMatchingSnapshot, error)
}

type matchingSealedProviderSnapshot func(context.Context, []string, []string) (persistence.ProviderMatchingSnapshot, error)

// PrepareSealedForRun binds acquisition results to the immutable target capture
// registered at admission. It does not widen the sealed cache-key scope.
func (evaluator *MatchingEvaluationService) PrepareSealedForRun(ctx context.Context, reader matchingRunFenceReader, runID uuid.UUID, input persistence.MatchingAcquisitionEvaluationInput) (PreparedMatchingEvaluation, error) {
	return evaluator.prepareSealedForRun(ctx, reader, runID, input, false, nil)
}

func (evaluator *MatchingEvaluationService) prepareSealedForRun(ctx context.Context, reader matchingRunFenceReader, runID uuid.UUID, input persistence.MatchingAcquisitionEvaluationInput, refreshReview bool, reviewThreshold *float64) (PreparedMatchingEvaluation, error) {
	if reader == nil {
		return PreparedMatchingEvaluation{}, fmt.Errorf("matching run fence reader is unavailable")
	}
	fence, exists, err := reader.GetMatchingRunFence(ctx, runID)
	if err != nil {
		return PreparedMatchingEvaluation{}, err
	}
	if !exists || fence.Version != 2 || len(input.GroupIDs) != 1 || input.GroupIDs[0] != fence.GroupID {
		return PreparedMatchingEvaluation{}, fmt.Errorf("sealed matching scope differs from immutable target")
	}
	var provider matchingSealedProviderSnapshot
	if len(fence.LayoutTarget) != 0 {
		accepted, ok := reader.(matchingArtistSnapshotReader)
		if !ok {
			return PreparedMatchingEvaluation{}, fmt.Errorf("accepted artist matching snapshot reader is unavailable")
		}
		provider = func(ctx context.Context, releases, responseKeys []string) (persistence.ProviderMatchingSnapshot, error) {
			if refreshReview {
				// Verify discovery against this run's immutable receipts, but
				// rescore the sealed shortlist using current exact lookups.
				owned, err := accepted.GetAcceptedArtistMatchingSnapshot(ctx, runID, nil, input.CatalogCacheKeys)
				if err != nil {
					return persistence.ProviderMatchingSnapshot{}, err
				}
				current, err := evaluator.provider.GetMusicBrainzMatchingSnapshot(ctx, owned.Source.Endpoint, owned.Source.ConfigurationIdentity, releases, input.ReleaseLookupCacheKeys)
				if err != nil {
					return persistence.ProviderMatchingSnapshot{}, err
				}
				if current.Source.ID != owned.Source.ID || current.Source.ProviderID != owned.Source.ProviderID ||
					current.Source.Namespace != owned.Source.Namespace || current.Source.Endpoint != owned.Source.Endpoint ||
					current.Source.ConfigurationIdentity != owned.Source.ConfigurationIdentity {
					return persistence.ProviderMatchingSnapshot{}, persistence.ErrIncomingMatchConflict
				}
				observed := current
				current.ObservedProjection = &observed
				return current, nil
			}
			if input.CanonicalDependencies != nil {
				canonical, ok := reader.(matchingCanonicalArtistSnapshotReader)
				if !ok {
					return persistence.ProviderMatchingSnapshot{}, fmt.Errorf("canonical accepted artist matching snapshot reader is unavailable")
				}
				return canonical.GetCanonicalAcceptedArtistMatchingSnapshot(ctx, runID, releases, responseKeys)
			}
			return accepted.GetAcceptedArtistMatchingSnapshot(ctx, runID, releases, responseKeys)
		}
	}
	if refreshReview {
		// Review refresh owns its independently recomputed canonical fence.
		input.CanonicalDependencies = nil
	}
	prepared, err := evaluator.prepareSealed(ctx, input, &fence, provider, reviewThreshold)
	if err != nil {
		return prepared, err
	}
	prepared.evaluation.TargetFenceVersion = 2
	prepared.evaluation.TargetCaptureDigest = fence.CaptureDigest
	return prepared, nil
}

func (evaluator *MatchingEvaluationService) prepareSealed(ctx context.Context, input persistence.MatchingAcquisitionEvaluationInput, fence *persistence.MatchingRunFenceSnapshot, provider matchingSealedProviderSnapshot, reviewThreshold *float64) (PreparedMatchingEvaluation, error) {
	var prepared PreparedMatchingEvaluation
	if evaluator == nil || evaluator.groups == nil || evaluator.captures == nil || evaluator.provider == nil || evaluator.results == nil || evaluator.config == nil {
		return prepared, fmt.Errorf("matching evaluation dependencies are unavailable")
	}
	if (input.SchemaVersion != 1 && input.SchemaVersion != 2) || len(input.GroupIDs) == 0 || len(input.ReleaseIDs) > 10 ||
		input.SchemaVersion == 2 && (len(input.ReleaseLookupCacheKeys) != len(input.ReleaseIDs) || len(input.CatalogCacheKeys) == 0) {
		return prepared, fmt.Errorf("sealed matching evaluation scope is invalid")
	}
	expected, err := captureMatchingEvaluationRevisions(ctx, input.GroupIDs, evaluator.results)
	if err != nil {
		return prepared, err
	}
	prepared.ExpectedRevisions = expected
	grouping, err := evaluator.groups.Snapshot(ctx)
	if err != nil {
		return prepared, err
	}
	groups, err := requestedMatchingGroups(grouping.Groups, input.GroupIDs)
	if err != nil {
		if fence != nil {
			return prepared, ErrMatchingEvaluationDeferred
		}
		return prepared, err
	}
	if fence != nil {
		if len(groups) != 1 || groups[0].Revision != fence.ActiveGroupRevision {
			return prepared, ErrMatchingEvaluationDeferred
		}
		// Scoring uses the visible members, but the sealed result continues
		// to identify the raw grouping revision recorded by admission.
		grouping.Groups = slices.Clone(grouping.Groups)
		for i := range grouping.Groups {
			if grouping.Groups[i].ID == fence.GroupID {
				grouping.Groups[i].Revision = fence.GroupRevision
			}
		}
	}
	for _, group := range groups {
		if len(group.UnreadyMembers) != 0 {
			return prepared, ErrMatchingEvaluationDeferred
		}
	}
	var captures []persistence.IncomingGroupingCapture
	var layoutThreshold *float64
	if fence != nil && len(fence.LayoutTarget) != 0 {
		var threshold float64
		captures, threshold, err = persistence.DecodeMatchingLayoutTarget(fence.LayoutTarget, fence.GroupID, MatchingLayoutPolicyVersion)
		layoutThreshold = &threshold
		if reviewThreshold != nil {
			layoutThreshold = reviewThreshold
		}
	} else {
		captures, err = evaluator.readMatchingWitnessCaptures(ctx, grouping, groups)
	}
	if err != nil {
		return prepared, err
	}
	config, err := evaluator.config.GetMusicBrainzConfig(ctx)
	if err != nil {
		return prepared, err
	}
	if config.Identity == "" {
		return prepared, fmt.Errorf("matching evaluation requires saved MusicBrainz configuration identity")
	}
	memberIDs := make(map[uuid.UUID]bool)
	for _, group := range groups {
		for _, member := range group.Members {
			memberIDs[member] = true
		}
	}
	if input.SchemaVersion == 1 && len(input.EvidenceCacheKeysByFile) != len(memberIDs) ||
		input.SchemaVersion == 2 && len(input.EvidenceCacheKeysByFile) != 0 {
		return prepared, fmt.Errorf("sealed matching evaluation response provenance does not cover its members")
	}
	releaseSet, evidenceSet := make(map[string]bool), make(map[string]bool)
	for _, releaseID := range input.ReleaseIDs {
		id, parseErr := uuid.Parse(releaseID)
		if parseErr != nil || id.String() != releaseID {
			return prepared, fmt.Errorf("sealed matching evaluation contains an invalid release identity")
		}
		releaseSet[releaseID] = true
	}
	for fileID, keys := range input.EvidenceCacheKeysByFile {
		if !memberIDs[fileID] || len(keys) == 0 {
			return prepared, fmt.Errorf("sealed matching evaluation response provenance has an invalid member")
		}
		for _, key := range keys {
			if strings.TrimSpace(key) == "" {
				return prepared, fmt.Errorf("sealed matching evaluation response provenance contains an empty key")
			}
			evidenceSet[key] = true
		}
	}
	for _, key := range input.ReleaseLookupCacheKeys {
		if strings.TrimSpace(key) == "" || !strings.HasPrefix(key, "release-lookup:") {
			return prepared, fmt.Errorf("sealed matching release lookup scope is invalid")
		}
		evidenceSet[key] = true
	}
	for _, key := range input.CatalogCacheKeys {
		if strings.TrimSpace(key) == "" {
			return prepared, fmt.Errorf("sealed matching catalog response scope is invalid")
		}
		if evidenceSet[key] {
			return prepared, fmt.Errorf("sealed matching response scope contains duplicate keys")
		}
		evidenceSet[key] = true
	}
	if input.SchemaVersion == 2 && len(evidenceSet) != len(input.ReleaseLookupCacheKeys)+len(input.CatalogCacheKeys) {
		return prepared, fmt.Errorf("sealed matching release lookup scope contains duplicates")
	}
	releaseKeys, evidenceKeys := sortedMatchingKeys(releaseSet), sortedMatchingKeys(evidenceSet)
	if provider == nil {
		provider = func(ctx context.Context, releases, keys []string) (persistence.ProviderMatchingSnapshot, error) {
			return evaluator.provider.GetMusicBrainzMatchingSnapshot(
				ctx, musicBrainzEndpoint(config), config.Identity, releases, keys,
			)
		}
	}
	providerSnapshot, err := provider(ctx, releaseKeys, evidenceKeys)
	if err != nil {
		return prepared, err
	}
	if input.CanonicalDependencies != nil {
		if fence == nil || len(fence.LayoutTarget) == 0 {
			return prepared, persistence.ErrMatchingCanonicalDependenciesStale
		}
		if err := validateSealedCanonicalGraph(*input.CanonicalDependencies, providerSnapshot); err != nil {
			return prepared, err
		}
	}
	// Discovery responses are validated against the run's immutable receipts,
	// not against mutable provider-cache revisions. Only lookup dependencies
	// remain in the publication fence for accepted artist snapshots.
	if providerSnapshot.ObservedProjection != nil {
		evidenceKeys = append([]string(nil), input.ReleaseLookupCacheKeys...)
		slices.Sort(evidenceKeys)
	}
	if len(providerSnapshot.Releases) != len(releaseKeys) {
		return prepared, fmt.Errorf("sealed matching release graph is incomplete")
	}
	for index, release := range providerSnapshot.Releases {
		if release.ProviderKey != releaseKeys[index] || input.SchemaVersion == 2 && !release.Complete {
			return prepared, fmt.Errorf("sealed matching release graph differs from selected catalog identities")
		}
	}
	if input.SchemaVersion == 2 {
		for _, key := range input.ReleaseLookupCacheKeys {
			response := providerSnapshot.Responses[key]
			if response == nil || len(response.Payload) == 0 {
				return prepared, fmt.Errorf("sealed matching accepted release lookup projection is incomplete")
			}
		}
	}
	releasesByFile := make(map[uuid.UUID][]string, len(memberIDs))
	searchKeysByFile := make(map[uuid.UUID]MatchingSearchKeys, len(memberIDs))
	for id := range memberIDs {
		releasesByFile[id] = append([]string(nil), releaseKeys...)
		searchKeysByFile[id] = MatchingSearchKeys{}
	}
	results, err := EvaluateMatchingSnapshot(ctx, MatchingEvaluationSnapshot{
		Grouping: grouping, Captures: captures, Provider: providerSnapshot,
		RequestedGroupIDs: input.GroupIDs, TargetFenceVersion: targetFenceVersion(fence), ReleaseKeysByFile: releasesByFile, SearchKeysByFile: searchKeysByFile,
		allowMissingSearchKeys: true, layoutThreshold: layoutThreshold,
	})
	if err != nil {
		return prepared, err
	}
	for _, result := range results {
		if result.Decision == MatchingDecisionDeferred {
			prepared.Results = results
			return prepared, ErrMatchingEvaluationDeferred
		}
	}
	if input.CanonicalDependencies != nil {
		if err := attachSealedCanonicalDependencies(results, *input.CanonicalDependencies); err != nil {
			return prepared, err
		}
	}
	combined, err := combineMatchingGroupResults(results, providerSnapshot, releaseKeys, evidenceKeys)
	if err != nil {
		return prepared, err
	}
	combined.ScopeVersion = 4
	combined.Provider.ObservedProjection = providerSnapshot.ObservedProjection
	if fence != nil {
		combined.TargetFenceVersion = 2
		combined.TargetCaptureDigest = fence.CaptureDigest
	}
	prepared.Results, prepared.evaluation = results, combined
	return prepared, nil
}

func attachSealedCanonicalDependencies(results []MatchingGroupEvaluationResult, sealed persistence.MatchingCanonicalDependencies) error {
	if len(results) != 1 || len(results[0].Result.Groups) != 1 {
		return persistence.ErrMatchingCanonicalDependenciesStale
	}
	deps := sealed
	deps.Entities = slices.Clone(sealed.Entities)
	deps.Discographies = slices.Clone(sealed.Discographies)
	results[0].Result.Groups[0].CanonicalDependencies = &deps
	return nil
}

func validateSealedCanonicalGraph(sealed persistence.MatchingCanonicalDependencies, snapshot persistence.ProviderMatchingSnapshot) error {
	if snapshot.CanonicalDependencies == nil ||
		snapshot.Source.ID != sealed.Scope.ProviderSourceID ||
		snapshot.Source.ConfigurationIdentity != sealed.Scope.ConfigurationIdentity {
		return persistence.ErrMatchingCanonicalDependenciesStale
	}
	refs := make(map[persistence.MatchingCanonicalKey]persistence.MatchingCanonicalEntityRef)
	for _, ref := range snapshot.CanonicalDependencies.Entities {
		refs[persistence.MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}] = ref
	}
	for _, release := range snapshot.Releases {
		ref, ok := refs[persistence.MatchingCanonicalKey{Kind: "release", MBID: release.ProviderKey}]
		if !ok || ref.Absent {
			return persistence.ErrMatchingCanonicalDependenciesStale
		}
		for _, track := range release.Tracks {
			if _, ok := refs[persistence.MatchingCanonicalKey{Kind: "recording", MBID: track.RecordingProviderKey}]; !ok {
				return persistence.ErrMatchingCanonicalDependenciesStale
			}
		}
	}
	normalized, err := persistence.MergeMatchingCanonicalDependencies(sealed)
	if err != nil {
		return err
	}
	merged, err := persistence.MergeMatchingCanonicalDependencies(sealed, *snapshot.CanonicalDependencies)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(normalized, merged) {
		return persistence.ErrMatchingCanonicalDependenciesStale
	}
	return nil
}

func targetFenceVersion(fence *persistence.MatchingRunFenceSnapshot) int {
	if fence == nil {
		return 0
	}
	return fence.Version
}
