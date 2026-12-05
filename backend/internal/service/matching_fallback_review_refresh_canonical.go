package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

// canonicalFallbackReviewStage is a witness, not a new calculation receipt.
// Reference identifies the immutable historical calculation; Dependencies
// fence the current headers and scoring graph actually used for this stage.
type canonicalFallbackReviewStage struct {
	Reference    persistence.MatchingFallbackSealCalculationReference
	Shortlist    persistence.MatchingAcceptedShortlist
	Dependencies persistence.MatchingCanonicalDependencies
	Decision     persistence.MatchingLayoutDecision
}

// canonicalFallbackReviewResult is review-only and grants no apply authority.
// Releases is the terminal stage's exact scoring inventory.
type canonicalFallbackReviewResult struct {
	Decision     persistence.MatchingLayoutDecision
	Releases     []persistence.MatchingRelease
	Stages       []canonicalFallbackReviewStage
	Dependencies persistence.MatchingCanonicalDependencies
}

type canonicalFallbackReviewReader interface {
	matchingCanonicalDataReader
	matchingCanonicalSnapshotReader
}

type canonicalFallbackReviewRefreshStore interface {
	LoadCanonicalFallbackMatchingReviewRefresh(context.Context, persistence.MatchingCanonicalReviewDrift) (persistence.CanonicalFallbackMatchingReviewScope, bool, error)
	PublishCanonicalFallbackMatchingReviewRefresh(context.Context, persistence.MatchingCanonicalReviewDrift, persistence.CanonicalFallbackMatchingReviewScope, []persistence.CanonicalFallbackMatchingReviewStage, persistence.IncomingMatchEvaluation) (bool, error)
}

// refreshCanonicalFallback produces a generic review preview, never an apply
// decision. The publisher separately authenticates and fences its witnesses.
func (detector *ArtistMatchingReviewRefreshDetector) refreshCanonicalFallback(ctx context.Context, drift persistence.MatchingCanonicalReviewDrift) (bool, error) {
	store, ok := detector.candidates.(canonicalFallbackReviewRefreshStore)
	if !ok || drift.AuthorityMode != "automatic" || detector.evaluator == nil || detector.evaluator.config == nil {
		return false, nil
	}
	reader, ok := detector.evaluator.provider.(canonicalFallbackReviewReader)
	if !ok {
		return false, nil
	}
	scope, found, err := store.LoadCanonicalFallbackMatchingReviewRefresh(ctx, drift)
	if err != nil || !found {
		return false, err
	}
	config, err := detector.evaluator.config.GetMusicBrainzConfig(ctx)
	if err != nil {
		return false, err
	}
	if config.Identity != scope.Seal.SourceConfiguration || musicBrainzEndpoint(config) != scope.Seal.Endpoint {
		return false, nil
	}
	threshold, err := strconv.ParseFloat(scope.PairThreshold, 64)
	if err != nil {
		return false, nil
	}
	result, found, err := calculateCanonicalFallbackReview(ctx, scope.Seal, scope.History, reader, threshold)
	if err != nil || !found {
		return false, err
	}
	terminal := result.Stages[len(result.Stages)-1]
	releaseIDs := slices.Clone(terminal.Shortlist.ReleaseIDs)
	slices.Sort(releaseIDs)
	searchKey := scope.History[terminal.Reference.StageIndex].SearchCacheKey
	graph, err := reader.GetCanonicalMusicBrainzMatchingSnapshot(ctx, scope.Seal.Endpoint, scope.Seal.SourceConfiguration, releaseIDs, []string{searchKey})
	if err != nil {
		return false, canonicalReviewGraphReadError(ctx, err)
	}
	if graph.CanonicalDependencies != nil {
		_, valid, err := mergeCanonicalFallbackReviewDependencies(result.Dependencies, *graph.CanonicalDependencies)
		if err != nil || !valid {
			return false, err
		}
	}
	evaluation, ok := canonicalFallbackReviewEvaluation(ctx, scope.Seal, result, graph, searchKey, releaseIDs)
	if !ok {
		return false, nil
	}
	stages := make([]persistence.CanonicalFallbackMatchingReviewStage, len(result.Stages))
	for i, stage := range result.Stages {
		stages[i] = persistence.CanonicalFallbackMatchingReviewStage{
			Reference: stage.Reference, Shortlist: stage.Shortlist, Dependencies: stage.Dependencies, Decision: stage.Decision,
		}
	}
	_, err = store.PublishCanonicalFallbackMatchingReviewRefresh(ctx, drift, scope, stages, evaluation)
	if err != nil {
		return false, err
	}
	// A false CAS means another writer owns the result; do not stale it here.
	return true, nil
}

func canonicalFallbackReviewEvaluation(
	ctx context.Context, seal persistence.MatchingFallbackSealAuthority, result canonicalFallbackReviewResult,
	graph persistence.ProviderMatchingSnapshot, searchKey string, releaseIDs []string,
) (persistence.IncomingMatchEvaluation, bool) {
	if graph.CanonicalDependencies == nil || graph.Source.ID != seal.SourceID || graph.Source.ProviderID != seal.ProviderID ||
		graph.Source.Endpoint != seal.Endpoint || graph.Source.ConfigurationIdentity != seal.SourceConfiguration ||
		graph.Source.Namespace == "" || graph.AcceptedProjectionRevision == "" || searchKey == "" ||
		len(graph.Releases) != len(releaseIDs) {
		return persistence.IncomingMatchEvaluation{}, false
	}
	deps, err := persistence.MergeMatchingCanonicalDependencies(result.Dependencies, *graph.CanonicalDependencies)
	if err != nil {
		return persistence.IncomingMatchEvaluation{}, false
	}
	refs := make(map[string]bool)
	for _, ref := range graph.CanonicalDependencies.Entities {
		if ref.Kind == "release" && !ref.Absent {
			refs[ref.MBID] = true
		}
	}
	seen := make(map[string]bool)
	selectedKey := ""
	for _, release := range graph.Releases {
		if !slices.Contains(releaseIDs, release.ProviderKey) || seen[release.ProviderKey] || !refs[release.ProviderKey] ||
			release.ID == uuid.Nil || !release.Complete {
			return persistence.IncomingMatchEvaluation{}, false
		}
		seen[release.ProviderKey] = true
		if result.Decision.ProviderReleaseID != nil && release.ID == *result.Decision.ProviderReleaseID {
			selectedKey = release.ProviderKey
		}
	}
	if result.Decision.Status == persistence.MatchingLayoutDecisionSelected && selectedKey == "" {
		return persistence.IncomingMatchEvaluation{}, false
	}
	prepared, err := prepareSealedReviewOnly(ctx, seal)
	if err != nil {
		return persistence.IncomingMatchEvaluation{}, false
	}
	inventory := prepared.FrozenInventory
	snapshot := MatchingEvaluationSnapshot{Grouping: IncomingGroupingSnapshot{Files: inventory.Files}, Provider: graph}
	proposal := makeMatchingReviewProposal(snapshot, inventory.Group, inventory.MemberFences, releaseIDs, selectedKey)
	evidence, err := json.Marshal(map[string]any{"schema_version": 1, "review_proposal": proposal})
	if err != nil {
		return persistence.IncomingMatchEvaluation{}, false
	}
	revision := matchingCachedRevision(graph.Responses[searchKey])
	return persistence.IncomingMatchEvaluation{
		ScopeVersion: 4, TargetFenceVersion: 2, TargetRunID: seal.RunID,
		TargetCapture: seal.Target.Capture, TargetCaptureDigest: seal.Target.CaptureDigest,
		ExpectedGroupsRevision: "frozen:" + seal.Digest, PolicyVersion: MatchingPolicyVersion,
		MatchingAuthorityMode: "automatic", MatchingAuthorityRevisions: map[uuid.UUID]int64{inventory.Group.ID: seal.GroupAuthority.Revision},
		Provider: persistence.IncomingMatchProviderFence{
			ProviderID: graph.Source.ProviderID, ProviderSourceID: graph.Source.ID, Namespace: graph.Source.Namespace,
			Endpoint: graph.Source.Endpoint, ConfigurationIdentity: graph.Source.ConfigurationIdentity,
			CacheKey: searchKey, CacheRevision: revision, CacheRevisions: map[string]*string{searchKey: revision},
			AcceptedProjectionRevision: graph.AcceptedProjectionRevision, ReleaseKeys: releaseIDs,
		},
		Groups: []persistence.IncomingMatchGroupEvaluation{{
			GroupID: inventory.Group.ID, GroupRevision: inventory.Group.Revision, Members: inventory.MemberFences,
			Evidence: evidence, CanonicalDependencies: &deps,
		}},
	}, true
}

// calculateCanonicalFallbackReview consumes contexts authenticated against the
// persisted seal and receipts by its caller. It additionally binds every input
// digest to the corresponding seal reference. An unprovable result returns
// false; no historical context, receipt or seal is modified.
//
// A future writer must independently reload the seal and every referenced
// context, require exactly this contiguous consulted prefix, validate the
// terminal decision against the plan, and transactionally recheck all current
// dependencies and the review/target/provider fences before publication.
func calculateCanonicalFallbackReview(
	ctx context.Context, seal persistence.MatchingFallbackSealAuthority,
	history []persistence.MatchingFallbackCalculationContext, reader canonicalFallbackReviewReader, threshold float64,
) (canonicalFallbackReviewResult, bool, error) {
	var result canonicalFallbackReviewResult
	if reader == nil || seal.RunID == uuid.Nil || seal.CanonicalDependencies == nil ||
		len(history) != len(seal.ProofHistory) || len(history) == 0 {
		return result, false, nil
	}
	var plan policy.TypedFallbackQueryPlan
	if _, err := policy.CanonicalFallbackQueryPlan(seal.Intent.FallbackQueryPlan); err != nil ||
		json.Unmarshal(seal.Intent.FallbackQueryPlan, &plan) != nil || len(history) > len(plan.Stages) {
		return result, false, nil
	}
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: seal.SourceID, ConfigurationIdentity: seal.SourceConfiguration}
	if seal.SourceID == uuid.Nil || seal.ProviderID == uuid.Nil || seal.Endpoint == "" ||
		seal.SourceConfiguration == "" || seal.SourceConfiguration != seal.RunProviderConfiguration ||
		seal.CanonicalDependencies.Scope != scope {
		return result, false, nil
	}
	captures, _, err := persistence.DecodeMatchingLayoutTarget(seal.Intent.LayoutTarget, seal.Target.GroupID, MatchingLayoutPolicyVersion)
	if _, thresholdErr := persistence.CanonicalMatchingLayoutThreshold(threshold); err != nil || thresholdErr != nil {
		return result, false, nil
	}
	var sets []persistence.MatchingCanonicalDependencies
	var previousRevision int64
	for i, historical := range history {
		if err := ctx.Err(); err != nil {
			return canonicalFallbackReviewResult{}, false, err
		}
		ref := seal.ProofHistory[i]
		digest, err := persistence.MatchingFallbackCalculationInputDigest(historical)
		kind, _, knownKind := policy.ProviderKindForFallbackStage(plan.Stages[i].Kind)
		if err != nil || ref.SchemaVersion != 1 || ref.StageIndex != i || historical.StageIndex != i ||
			ref.AcquisitionRevision != historical.AcquisitionRevision || historical.AcquisitionRevision <= previousRevision ||
			ref.InputDigest != digest || historical.RunID != seal.RunID ||
			!reflect.DeepEqual(historical.Intent, seal.Intent) || !reflect.DeepEqual(historical.Target, seal.Target) ||
			historical.RunSourceID != seal.SourceID || historical.RunProviderID != seal.ProviderID ||
			historical.RunEndpoint != seal.Endpoint || historical.RunConfiguration != seal.SourceConfiguration ||
			!knownKind || historical.SearchKind != kind || historical.SearchReceipt.RunID != seal.RunID ||
			historical.SearchReceipt.StageIndex != i || historical.SearchReceipt.ProviderSourceID != scope.ProviderSourceID ||
			historical.SearchReceipt.ConfigurationIdentity != scope.ConfigurationIdentity ||
			historical.SearchReceipt.CacheKey == "" || historical.SearchReceipt.CacheKey != historical.SearchCacheKey ||
			historical.CanonicalUniverse == nil || historical.CanonicalUniverse.Kind != historical.SearchKind ||
			persistence.ValidateMatchingFallbackUniverse(*historical.CanonicalUniverse, historical.SearchReceipt) != nil {
			return canonicalFallbackReviewResult{}, false, nil
		}
		previousRevision = historical.AcquisitionRevision
		keys := make([]persistence.MatchingCanonicalKey, 0, len(historical.CanonicalUniverse.ReleaseIDs))
		for _, id := range historical.CanonicalUniverse.ReleaseIDs {
			keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
		}
		data, err := reader.ReadCanonicalMatchingData(ctx, scope, keys, nil)
		if err != nil {
			if ctx.Err() != nil {
				return canonicalFallbackReviewResult{}, false, ctx.Err()
			}
			return canonicalFallbackReviewResult{}, false, err
		}
		if data.Dependencies.Scope != scope {
			return canonicalFallbackReviewResult{}, false, nil
		}
		shortlist, err := matchingFallbackCanonicalShortlist(historical.SearchKind, historical.SearchReceipt.Payload, captures, data)
		if err != nil {
			return canonicalFallbackReviewResult{}, false, nil
		}
		deps := data.Dependencies
		var releases []persistence.MatchingRelease
		if len(shortlist.RankedReleaseIDs) > 0 {
			lookupKeys := make([]string, len(shortlist.RankedReleaseIDs))
			for j, id := range shortlist.RankedReleaseIDs {
				lookupKeys[j] = "release-lookup:" + id
			}
			graph, err := reader.GetCanonicalMusicBrainzMatchingSnapshot(ctx, seal.Endpoint, scope.ConfigurationIdentity, shortlist.RankedReleaseIDs, lookupKeys)
			if err != nil {
				return canonicalFallbackReviewResult{}, false, canonicalReviewGraphReadError(ctx, err)
			}
			if graph.CanonicalDependencies == nil || graph.CanonicalDependencies.Scope != scope ||
				graph.Source.ID != seal.SourceID || graph.Source.ProviderID != seal.ProviderID ||
				graph.Source.Endpoint != seal.Endpoint || graph.Source.ConfigurationIdentity != scope.ConfigurationIdentity {
				return canonicalFallbackReviewResult{}, false, nil
			}
			covered := make(map[string]bool, len(shortlist.RankedReleaseIDs))
			for _, ref := range graph.CanonicalDependencies.Entities {
				if ref.Kind == "release" && !ref.Absent {
					covered[ref.MBID] = true
				}
			}
			for _, id := range shortlist.RankedReleaseIDs {
				if !covered[id] {
					return canonicalFallbackReviewResult{}, false, nil
				}
			}
			var valid bool
			deps, valid, err = mergeCanonicalFallbackReviewDependencies(deps, *graph.CanonicalDependencies)
			if err != nil || !valid {
				return canonicalFallbackReviewResult{}, false, err
			}
			releases = graph.Releases
		}
		stage, err := calculateMatchingLayoutStage(ctx, captures, shortlist.RankedReleaseIDs, releases, threshold, func() ([]MatchingInput, error) {
			return scoreFallbackLayoutReleases(ctx, captures, historical.SearchKind, historical.SearchReceipt, releases)
		})
		if err != nil {
			if ctx.Err() != nil {
				return canonicalFallbackReviewResult{}, false, ctx.Err()
			}
			return canonicalFallbackReviewResult{}, false, nil
		}
		decision, err := stage.DurableDecision()
		if err != nil || decision.Status == persistence.MatchingLayoutDecisionIndeterminate {
			return canonicalFallbackReviewResult{}, false, nil
		}
		result.Stages = append(result.Stages, canonicalFallbackReviewStage{Reference: ref, Shortlist: shortlist, Dependencies: deps, Decision: decision})
		sets = append(sets, deps)
		if decision.Status == persistence.MatchingLayoutDecisionSelected || i+1 == len(plan.Stages) {
			result.Decision, result.Releases = decision, releases
			var valid bool
			result.Dependencies, valid, err = mergeCanonicalFallbackReviewDependencies(sets...)
			if err != nil || !valid {
				return canonicalFallbackReviewResult{}, false, err
			}
			return result, true, nil
		}
	}
	// A later stage would be required, but the original run never executed it.
	return canonicalFallbackReviewResult{}, false, nil
}

// Invalid individual observations are unprovable; a conflict between valid
// snapshots is a race and must remain eligible for another scan.
func mergeCanonicalFallbackReviewDependencies(sets ...persistence.MatchingCanonicalDependencies) (persistence.MatchingCanonicalDependencies, bool, error) {
	for _, set := range sets {
		if _, err := persistence.MergeMatchingCanonicalDependencies(set); err != nil {
			return persistence.MatchingCanonicalDependencies{}, false, nil
		}
		if len(sets) > 0 && set.Scope != sets[0].Scope {
			return persistence.MatchingCanonicalDependencies{}, false, nil
		}
	}
	deps, err := persistence.MergeMatchingCanonicalDependencies(sets...)
	if errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) {
		return persistence.MatchingCanonicalDependencies{}, false, errCanonicalReviewRetry
	}
	return deps, err == nil, err
}
