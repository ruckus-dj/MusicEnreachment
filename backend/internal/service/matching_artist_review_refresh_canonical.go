package service

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type canonicalArtistReviewRefreshStore interface {
	LoadCanonicalArtistMatchingReviewCandidate(context.Context, persistence.MatchingCanonicalReviewDrift) (persistence.ArtistMatchingReviewRefreshCandidate, bool, error)
	PublishCanonicalArtistMatchingReviewRefresh(context.Context, persistence.ArtistMatchingReviewRefreshCandidate, persistence.IncomingMatchEvaluation) (bool, error)
}

var errCanonicalArtistReviewUnprovable = errors.New("canonical artist review dependencies are invalid")

// refreshCanonicalArtist returns false when the exact current inputs cannot
// prove a replacement; the caller then marks the original review stale.
func (detector *ArtistMatchingReviewRefreshDetector) refreshCanonicalArtist(ctx context.Context, drift persistence.MatchingCanonicalReviewDrift) (bool, error) {
	store, ok := detector.candidates.(canonicalArtistReviewRefreshStore)
	if !ok || drift.AuthorityMode != "automatic" {
		return false, nil
	}
	dataReader, ok := detector.evaluator.provider.(matchingCanonicalDataReader)
	if !ok {
		return false, nil
	}
	graphReader, ok := detector.evaluator.provider.(matchingCanonicalSnapshotReader)
	if !ok {
		return false, nil
	}
	if _, ok := detector.evaluator.groups.(currentMatchingGroupingReader); !ok {
		return false, nil
	}
	candidate, found, err := store.LoadCanonicalArtistMatchingReviewCandidate(ctx, drift)
	if err != nil || !found {
		return false, err
	}
	input, found, err := detector.candidates.LoadArtistMatchingReviewRefreshScope(ctx, candidate)
	if err != nil || !found {
		return false, err
	}
	if input.SchemaVersion != 2 || len(input.GroupIDs) != 1 || input.GroupIDs[0] != candidate.GroupID ||
		input.CanonicalDependencies == nil || len(input.CanonicalDependencies.Discographies) != 1 {
		return false, nil
	}
	scope := input.CanonicalDependencies.Scope
	artistID := input.CanonicalDependencies.Discographies[0].ArtistMBID
	config, err := detector.evaluator.config.GetMusicBrainzConfig(ctx)
	if err != nil {
		return false, err
	}
	if scope.ProviderSourceID != candidate.Provider.ProviderSourceID || scope.ConfigurationIdentity != config.Identity ||
		candidate.Provider.Endpoint != musicBrainzEndpoint(config) {
		return false, nil
	}
	fence, found, err := detector.runs.GetMatchingRunFence(ctx, candidate.RunID)
	if err != nil || !found {
		return false, err
	}
	if fence.Version != 2 || fence.GroupID != candidate.GroupID || len(fence.LayoutTarget) == 0 {
		return false, nil
	}
	captures, _, err := persistence.DecodeMatchingLayoutTarget(fence.LayoutTarget, fence.GroupID, MatchingLayoutPolicyVersion)
	if err != nil {
		return false, nil
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil || len(members) == 0 {
		return false, nil
	}
	// First obtain membership, then re-read it together with every exact header.
	// The selection helper rejects a membership change between these reads.
	probe, err := dataReader.ReadCanonicalMatchingData(ctx, scope, nil, []string{artistID})
	if err != nil {
		return false, err
	}
	if len(probe.Discographies) != 1 || len(probe.MissingDiscographies) != 0 {
		return false, nil
	}
	keys := []persistence.MatchingCanonicalKey{{Kind: "artist", MBID: artistID}}
	for _, id := range probe.Discographies[0].ReleaseKeys {
		keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
	}
	data, err := dataReader.ReadCanonicalMatchingData(ctx, scope, keys, []string{artistID})
	if err != nil {
		return false, err
	}
	if len(data.Discographies) == 1 && len(data.MissingDiscographies) == 0 {
		before, after := probe.Discographies[0], data.Discographies[0]
		if before.Key == after.Key && before.ContentRevision > 0 && after.ContentRevision > 0 &&
			(before.ContentRevision != after.ContentRevision || !sameCanonicalArtistMembership(before.ReleaseKeys, after.ReleaseKeys)) {
			return false, errCanonicalReviewRetry
		}
	}
	selection, err := selectCanonicalArtistReview(data, scope, artistID, members)
	if err != nil || len(selection.ReleaseIDs) == 0 {
		return false, nil
	}
	slices.Sort(selection.ReleaseIDs)
	var artistName string
	for _, entity := range data.Entities {
		if entity.Ref.Kind == "artist" && entity.Ref.MBID == artistID {
			artistName, err = matchingCanonicalArtistName(entity)
			break
		}
	}
	if err != nil {
		return false, nil
	}
	fit, available, err := MatchingArtistFit(members, artistName)
	if err != nil || !available || fit < 0.70 {
		return false, nil
	}
	lookupKeys := make([]string, len(selection.ReleaseIDs))
	for i, id := range selection.ReleaseIDs {
		lookupKeys[i] = "release-lookup:" + id
	}
	graph, err := graphReader.GetCanonicalMusicBrainzMatchingSnapshot(ctx, candidate.Provider.Endpoint, scope.ConfigurationIdentity, selection.ReleaseIDs, lookupKeys)
	if err != nil {
		return false, canonicalReviewGraphReadError(ctx, err)
	}
	if graph.CanonicalDependencies == nil || graph.Source.ID != scope.ProviderSourceID {
		return false, nil
	}
	deps, err := mergeCanonicalArtistReviewDependencies(selection.Dependencies, *graph.CanonicalDependencies)
	if errors.Is(err, errCanonicalArtistReviewUnprovable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	thresholdReader, ok := detector.evaluator.config.(interface {
		GetMatchingPairThreshold(context.Context) (float64, error)
	})
	if !ok {
		return false, nil
	}
	threshold, err := thresholdReader.GetMatchingPairThreshold(ctx)
	if err != nil {
		return false, err
	}
	prepared, err := detector.evaluator.prepareCanonicalArtistReview(ctx, candidate, fence, captures, graph, selection.ReleaseIDs, lookupKeys, deps, threshold)
	if err != nil {
		return false, err
	}
	revision, exists := prepared.ExpectedRevisions[candidate.GroupID]
	if len(prepared.ExpectedRevisions) != 1 || !exists || !sameOptionalRevision(revision, &candidate.EvaluationRevision) {
		return false, nil
	}
	_, err = store.PublishCanonicalArtistMatchingReviewRefresh(ctx, candidate, prepared.evaluation)
	if err != nil {
		return false, err
	}
	return true, nil
}

// A proven unavailable graph must remain distinct from a failed read.
func canonicalReviewGraphReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, persistence.ErrMatchingCanonicalGraphUnavailable) {
		return nil
	}
	return err
}

func sameCanonicalArtistMembership(left, right []string) bool {
	a, b := slices.Clone(left), slices.Clone(right)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func mergeCanonicalArtistReviewDependencies(headers, graph persistence.MatchingCanonicalDependencies) (persistence.MatchingCanonicalDependencies, error) {
	for _, set := range []persistence.MatchingCanonicalDependencies{headers, graph} {
		if _, err := persistence.MergeMatchingCanonicalDependencies(set); err != nil {
			return persistence.MatchingCanonicalDependencies{}, errCanonicalArtistReviewUnprovable
		}
	}
	if headers.Scope != graph.Scope {
		return persistence.MatchingCanonicalDependencies{}, errCanonicalArtistReviewUnprovable
	}
	deps, err := persistence.MergeMatchingCanonicalDependencies(headers, graph)
	if errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) {
		return deps, errCanonicalReviewRetry
	}
	return deps, err
}

func (evaluator *MatchingEvaluationService) prepareCanonicalArtistReview(ctx context.Context, candidate persistence.ArtistMatchingReviewRefreshCandidate, fence persistence.MatchingRunFenceSnapshot, captures []persistence.IncomingGroupingCapture, graph persistence.ProviderMatchingSnapshot, releases, lookupKeys []string, deps persistence.MatchingCanonicalDependencies, threshold float64) (PreparedMatchingEvaluation, error) {
	var prepared PreparedMatchingEvaluation
	expected, err := captureMatchingEvaluationRevisions(ctx, []uuid.UUID{candidate.GroupID}, evaluator.results)
	if err != nil {
		return prepared, err
	}
	grouping, err := evaluator.groups.Snapshot(ctx)
	if err != nil {
		return prepared, err
	}
	groups, err := requestedMatchingGroups(grouping.Groups, []uuid.UUID{candidate.GroupID})
	if err != nil || len(groups) != 1 || groups[0].Revision != fence.ActiveGroupRevision || len(groups[0].UnreadyMembers) != 0 {
		return prepared, ErrMatchingEvaluationDeferred
	}
	grouping.Groups = slices.Clone(grouping.Groups)
	for i := range grouping.Groups {
		if grouping.Groups[i].ID == fence.GroupID {
			grouping.Groups[i].Revision = fence.GroupRevision
		}
	}
	byFile := make(map[uuid.UUID][]string, len(groups[0].Members))
	search := make(map[uuid.UUID]MatchingSearchKeys, len(groups[0].Members))
	for _, member := range groups[0].Members {
		byFile[member] = slices.Clone(releases)
		search[member] = MatchingSearchKeys{}
	}
	results, err := EvaluateMatchingSnapshot(ctx, MatchingEvaluationSnapshot{
		Grouping: grouping, Captures: captures, Provider: graph, RequestedGroupIDs: []uuid.UUID{candidate.GroupID},
		TargetFenceVersion: 2, ReleaseKeysByFile: byFile, SearchKeysByFile: search,
		allowMissingSearchKeys: true, layoutThreshold: &threshold,
	})
	if err != nil {
		return prepared, err
	}
	if len(results) != 1 || results[0].Decision == MatchingDecisionDeferred {
		return prepared, ErrMatchingEvaluationDeferred
	}
	if err := attachSealedCanonicalDependencies(results, deps); err != nil {
		return prepared, err
	}
	combined, err := combineMatchingGroupResults(results, graph, releases, lookupKeys)
	if err != nil {
		return prepared, err
	}
	if len(combined.Groups) != 1 || combined.Groups[0].GroupID != candidate.GroupID {
		return prepared, fmt.Errorf("canonical artist review evaluation escaped its target")
	}
	combined.ScopeVersion = 4
	combined.TargetFenceVersion = 2
	combined.TargetCaptureDigest = fence.CaptureDigest
	prepared.ExpectedRevisions, prepared.Results, prepared.evaluation = expected, results, combined
	return prepared, nil
}
