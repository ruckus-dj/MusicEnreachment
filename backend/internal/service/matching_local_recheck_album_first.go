package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

const localAlbumFirstNoCandidates = "album_first_no_candidates"

// Keep discovery run-owned. Shared search responses can be refreshed without
// changing the accepted candidate universe or contributing to its pair scores.
type localAlbumFirstReceipt struct {
	Key        string   `json:"key"`
	Digest     string   `json:"digest"`
	ReleaseIDs []string `json:"release_ids"`
}

func (service *ProviderFetchService) retrieveArtistlessLocalRecheck(
	ctx context.Context,
	members []persistence.MatchingAcquisitionCapturedMember,
	scope *matchingLocalRecheckProviderScope,
) (MatchingLocalRecheckMusicBrainzRetrieval, error) {
	var result MatchingLocalRecheckMusicBrainzRetrieval
	plan, err := localAlbumFirstPlan(members)
	if err != nil {
		return result, err
	}
	if len(plan.Stages) == 0 {
		// Missing query evidence is not a successful empty provider response.
		// Keep the Local veto and store a retryable failure, not a continuation.
		return result, fmt.Errorf("%w: no usable album-first query", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}

	for _, stage := range plan.Stages {
		receipt, err := service.retrieveLocalAlbumFirstStage(ctx, scope, stage)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		result.AlbumFirst = append(result.AlbumFirst, receipt)
	}
	evidence := localAlbumFirstEvidence(result.AlbumFirst)
	evidence.SchemaVersion = persistence.MatchingProviderLayoutEvidenceVersion
	evidence.ProviderSourceID, evidence.ProviderID = scope.Source.ID, scope.Source.ProviderID
	evidence.Namespace, evidence.Endpoint = scope.Source.Namespace, scope.Source.Endpoint
	evidence.ConfigurationIdentity = scope.Source.ConfigurationIdentity
	result.Evidence = []persistence.MatchingProviderLayoutEvidence{evidence}
	result.Shortlist, result.CacheKeys = evidence.ReleaseKeys, evidence.HydrationKeys
	if len(result.Shortlist) == 0 {
		result.NoResult, result.Reason = true, localAlbumFirstNoCandidates
		result.Snapshot, err = service.cache.GetCanonicalMusicBrainzMatchingSnapshot(
			ctx, scope.Source.Endpoint, scope.Source.ConfigurationIdentity, nil, nil,
		)
	} else {
		result.Snapshot, err = service.hydrateRecoveryUniverse(ctx, scope, result.Shortlist)
	}
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("hydrate Local recheck release universe: %w", err)
	}
	if result.Snapshot.CanonicalDependencies == nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	if err := validateLocalAlbumFirstDirectLookup(result.AlbumFirst, result.Snapshot); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	result.Snapshot.SearchScores = nil
	result.CanonicalDependencies = result.Snapshot.CanonicalDependencies
	result.CanonicalScoringDependencies = result.Snapshot.CanonicalDependencies
	if err := sealLocalRecheckProviderRevision(&result); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	return result, nil
}

func localAlbumFirstPlan(members []persistence.MatchingAcquisitionCapturedMember) (policy.TypedFallbackQueryPlan, error) {
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return policy.TypedFallbackQueryPlan{}, err
	}
	plan, useArtist := policy.PlanFallbackQueries(tags)
	if useArtist {
		return policy.TypedFallbackQueryPlan{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	return plan, nil
}

func localAlbumFirstStageKey(stage policy.TypedFallbackQueryStage) (kind, key string, ok bool) {
	kind, prefix, ok := policy.ProviderKindForFallbackStage(stage.Kind)
	if !ok {
		return "", "", false
	}
	if kind == "provider_release_lookup" {
		return kind, prefix + ":" + stage.Query, true
	}
	return kind, fmt.Sprintf("%s:%d:%d:%s", prefix, stage.Offset, stage.Limit, stage.Query), true
}

func (service *ProviderFetchService) retrieveLocalAlbumFirstStage(
	ctx context.Context,
	scope *matchingLocalRecheckProviderScope,
	stage policy.TypedFallbackQueryStage,
) (localAlbumFirstReceipt, error) {
	kind, key, ok := localAlbumFirstStageKey(stage)
	if !ok {
		return localAlbumFirstReceipt{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	var (
		payload []byte
		ids     []string
		err     error
	)
	if kind == "provider_release_lookup" {
		payload, err = service.matchingRecheckReleaseLookup(ctx, scope, stage.Query, true)
		if errors.Is(err, musicbrainz.ErrEntityNotFound) {
			payload, err = persistence.MatchingFallbackReleaseLookupMiss(stage.Query), nil
		}
		if err != nil {
			return localAlbumFirstReceipt{}, err
		}
		ids, err = persistence.MatchingFallbackReleaseLookupIDs(stage.Query, payload)
	} else {
		page, fetchErr := service.matchingRecheckFallbackSearch(ctx, scope, kind, stage.Query, stage.Offset, stage.Limit)
		if fetchErr != nil {
			return localAlbumFirstReceipt{}, fetchErr
		}
		payload = page.Raw
		ids, err = persistence.FallbackSearchReleaseIDs(kind, payload)
	}
	if err != nil {
		return localAlbumFirstReceipt{}, fmt.Errorf("%w: invalid stage %q: %w",
			ErrMatchingLocalRecheckMusicBrainzIncomplete, stage.Kind, err)
	}
	digest, err := localAlbumFirstPayloadDigest(payload)
	if err != nil {
		return localAlbumFirstReceipt{}, err
	}
	return localAlbumFirstReceipt{Key: key, Digest: digest, ReleaseIDs: ids}, nil
}

func localAlbumFirstPayloadDigest(payload []byte) (string, error) {
	data, err := canonicalFallbackJSON(payload)
	if err != nil {
		return "", fmt.Errorf("%w: invalid album-first discovery payload: %w", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func localAlbumFirstEvidence(receipts []localAlbumFirstReceipt) persistence.MatchingProviderLayoutEvidence {
	var evidence persistence.MatchingProviderLayoutEvidence
	ids := make(map[string]struct{})
	for _, receipt := range receipts {
		if strings.HasPrefix(receipt.Key, "release-lookup:") {
			// A direct lookup gets its own receipt. The persistence shape
			// exposes it as a separate field only when it was the sole query.
			if len(receipts) == 1 {
				evidence.ReleaseLookupKey = receipt.Key
			}
		} else {
			evidence.QueryKeys = append(evidence.QueryKeys, receipt.Key)
		}
		for _, id := range receipt.ReleaseIDs {
			ids[id] = struct{}{}
		}
	}
	evidence.ReleaseKeys = slices.Sorted(maps.Keys(ids))
	for _, id := range evidence.ReleaseKeys {
		evidence.HydrationKeys = append(evidence.HydrationKeys, "release-lookup:"+id)
	}
	slices.Sort(evidence.QueryKeys)
	evidence.QueryKeys = slices.Compact(evidence.QueryKeys)
	return evidence
}

func validateLocalAlbumFirstTarget(
	captures []persistence.IncomingGroupingCapture, receipts []localAlbumFirstReceipt,
) error {
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	plan, err := localAlbumFirstPlan(members)
	if err != nil || len(plan.Stages) != len(receipts) {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	for i, stage := range plan.Stages {
		_, key, ok := localAlbumFirstStageKey(stage)
		if !ok || key != receipts[i].Key {
			return ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
	}
	return nil
}

func validateLocalAlbumFirstContinuation(result MatchingLocalRecheckRetrievalResult) error {
	if result.Recovery != nil || len(result.Evidence) != 1 || len(result.SearchKeys) != 0 || len(result.SearchScores) != 0 {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	for i, receipt := range result.AlbumFirst {
		digest, err := hex.DecodeString(receipt.Digest)
		if err != nil || len(digest) != sha256.Size {
			return ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
		for j, id := range receipt.ReleaseIDs {
			canonical, err := canonicalMBID(id)
			if err != nil || canonical != id || (j > 0 && receipt.ReleaseIDs[j-1] >= id) {
				return ErrMatchingLocalRecheckMusicBrainzIncomplete
			}
		}
		if id, direct := strings.CutPrefix(receipt.Key, "release-lookup:"); direct {
			canonical, err := canonicalMBID(id)
			if err != nil || canonical != id || i != 0 || len(receipt.ReleaseIDs) > 1 ||
				(len(receipt.ReleaseIDs) == 1 && receipt.ReleaseIDs[0] != id) {
				return ErrMatchingLocalRecheckMusicBrainzIncomplete
			}
		} else if !strings.HasPrefix(receipt.Key, "release-search:0:10:") &&
			!strings.HasPrefix(receipt.Key, "recording-search:0:10:") {
			return ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
	}
	expected := localAlbumFirstEvidence(result.AlbumFirst)
	evidence := result.Evidence[0]
	if !slices.Equal(expected.QueryKeys, evidence.QueryKeys) || expected.ReleaseLookupKey != evidence.ReleaseLookupKey ||
		!slices.Equal(expected.ReleaseKeys, evidence.ReleaseKeys) || !slices.Equal(expected.ReleaseKeys, result.Shortlist) ||
		!slices.Equal(expected.HydrationKeys, evidence.HydrationKeys) || !slices.Equal(expected.HydrationKeys, result.CacheKeys) ||
		len(evidence.PageKeys) != 0 || result.NoResult != (len(result.Shortlist) == 0) ||
		(result.NoResult && result.Reason != localAlbumFirstNoCandidates) || (!result.NoResult && result.Reason != "") {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	if result.CanonicalDependencies == nil ||
		!reflect.DeepEqual(result.CanonicalDependencies, result.CanonicalScoringDependencies) ||
		result.CanonicalDependencies.Scope.ProviderSourceID != evidence.ProviderSourceID ||
		result.CanonicalDependencies.Scope.ConfigurationIdentity != evidence.ConfigurationIdentity {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	return nil
}

func validateLocalAlbumFirstDirectLookup(receipts []localAlbumFirstReceipt, snapshot persistence.ProviderMatchingSnapshot) error {
	if len(receipts) == 0 || !strings.HasPrefix(receipts[0].Key, "release-lookup:") || len(receipts[0].ReleaseIDs) == 0 {
		return nil
	}
	direct := receipts[0]
	response := snapshot.Responses[direct.Key]
	if response == nil {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	digest, err := localAlbumFirstPayloadDigest(response.Payload)
	if err != nil || digest != direct.Digest {
		return fmt.Errorf("%w: accepted direct release lookup changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	return nil
}

func recheckLocalGlobal(
	ctx context.Context,
	input MatchingLayoutRecheckInput,
	reviewTies bool,
) (MatchingLayoutRecheck, error) {
	if input.AuthorityMode != "automatic" {
		return ineligibleMatchingLayoutRecheck("manual matching authority is never overridden"), nil
	}
	view, _, err := matchingLayoutStageFiles(input.Captures)
	if err != nil {
		return MatchingLayoutRecheck{}, err
	}
	localPairs, reason := matchingLayoutRecheckLocalPairs(view.Files, input.CurrentLocal, input.CurrentLocalAssignments)
	if reason != "" {
		return ineligibleMatchingLayoutRecheck(reason), nil
	}

	var tied bool
	stage, err := calculateMatchingLayoutUniverse(
		ctx, input.Captures, input.MusicBrainzShortlist, input.MusicBrainzSnapshot.Releases, input.Threshold,
		func() ([]MatchingInput, error) {
			return BuildLayoutMatchingInputs(input.Captures, input.MusicBrainzSnapshot, nil, input.MusicBrainzAcoustIDScores)
		},
		func(ctx context.Context, group MatchingGroupEvaluationInput) (MatchingLayoutSelection, error) {
			if !reviewTies {
				return SelectGlobalMatchingLayout(ctx, group, input.Threshold)
			}
			selection, exactTie, err := SelectGlobalMatchingLayoutWithTie(ctx, group, input.Threshold)
			tied = exactTie
			return selection, err
		},
	)
	if err != nil {
		return MatchingLayoutRecheck{}, err
	}
	result := MatchingLayoutRecheck{Status: MatchingLayoutRecheckIneligible, MusicBrainz: stage}
	if stage.Decision.Status != MatchingLayoutSelectionSelected {
		result.Reason = stage.Decision.Reason
		return result, nil
	}
	if stage.SplitLeftovers {
		result.Status = MatchingLayoutRecheckRetained
		result.Reason = "MusicBrainz needs a split and cannot be compared to the full Local layout"
		return result, nil
	}
	if stage.Decision.exactScore == nil {
		return MatchingLayoutRecheck{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}

	// Compare against the actual incumbent coordinates, not a re-solved Local
	// assignment and not the selector's display score.
	localEdges, err := BuildLayoutMatchingInputs(
		input.Captures, persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{input.CurrentLocal}},
		nil, input.CurrentLocalAcoustIDScores,
	)
	if err != nil {
		return MatchingLayoutRecheck{}, err
	}
	selected := make([]MatchingInput, 0, len(localPairs))
	for _, edge := range localEdges {
		key := matchingLayoutRecheckEdgeKey{fileID: edge.FileID, medium: edge.Medium, position: edge.Track}
		if localPairs[key] {
			selected = append(selected, edge)
			delete(localPairs, key)
		}
	}
	if len(localPairs) != 0 {
		result.Reason = "current Local assignment has no comparable saved pair"
		return result, nil
	}
	localScore, err := matchingLayoutRecheckScore(selected)
	if err != nil {
		return MatchingLayoutRecheck{}, err
	}
	result.CurrentLocalScore = localScore.RatString()
	result.MusicBrainzScore = stage.Decision.exactScore.RatString()
	result.Status = MatchingLayoutRecheckRetained
	if tied {
		result.Reason = "equally scored MusicBrainz recovery editions need manual review"
		return result, nil
	}
	if matchingLayoutRecheckStrictlyBetter(stage.Decision.exactScore, localScore) {
		result.Status = MatchingLayoutRecheckMusicBrainz
		return result, nil
	}
	result.Reason = "MusicBrainz is not strictly better than the current Local layout"
	return result, nil
}
