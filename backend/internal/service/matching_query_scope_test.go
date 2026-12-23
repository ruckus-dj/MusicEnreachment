package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type matchingAcoustIDSnapshotReader interface {
	GetAcoustIDMatchingSnapshot(context.Context, []string) (persistence.AcoustIDCachedResponseSnapshot, error)
}

// MatchingEvaluationQueryScope contains caller-selected exact cache identities.
// A file has one key per query family; the evaluator never invents, combines,
// or fans out provider searches.
type MatchingEvaluationQueryScope struct {
	GroupIDs           []uuid.UUID                      `json:"group_ids"`
	ReleaseKeysByFile  map[uuid.UUID][]string           `json:"release_keys_by_file"`
	SearchKeysByFile   map[uuid.UUID]MatchingSearchKeys `json:"search_keys_by_file"`
	AcoustIDKeysByFile map[uuid.UUID]string             `json:"acoustid_keys_by_file,omitempty"`
}

// EvaluateAndPersist reads only saved captures and provider cache state. If any
// group is unready, it returns deferred results without publishing any group.
func (evaluator *MatchingEvaluationService) EvaluateAndPersist(ctx context.Context, scope MatchingEvaluationQueryScope) ([]MatchingGroupEvaluationResult, error) {
	prepared, err := evaluator.Prepare(ctx, scope)
	if err != nil {
		return prepared.Results, err
	}
	if err := evaluator.results.ReplaceIfCurrent(ctx, prepared.evaluation, prepared.ExpectedRevisions); err != nil {
		return nil, err
	}
	return prepared.Results, nil
}

// Prepare evaluates exact persisted inputs and captures the prior evaluation
// revisions before reading any mutable evaluation inputs. It performs no writes.
func (evaluator *MatchingEvaluationService) Prepare(ctx context.Context, scope MatchingEvaluationQueryScope) (PreparedMatchingEvaluation, error) {
	var prepared PreparedMatchingEvaluation
	if evaluator == nil || evaluator.groups == nil || evaluator.captures == nil || evaluator.provider == nil || evaluator.results == nil || evaluator.config == nil {
		return prepared, fmt.Errorf("matching evaluation dependencies are unavailable")
	}
	if len(scope.GroupIDs) == 0 {
		return prepared, fmt.Errorf("matching evaluation requires an explicit group scope")
	}
	expectedRevisions, err := captureMatchingEvaluationRevisions(ctx, scope.GroupIDs, evaluator.results)
	if err != nil {
		return prepared, err
	}
	prepared.ExpectedRevisions = expectedRevisions
	grouping, err := evaluator.groups.Snapshot(ctx)
	if err != nil {
		return prepared, err
	}
	requestedGroups, err := requestedMatchingGroups(grouping.Groups, scope.GroupIDs)
	if err != nil {
		return prepared, err
	}
	scope, err = exactMatchingEvaluationScope(scope, requestedGroups)
	if err != nil {
		return prepared, err
	}
	for _, group := range requestedGroups {
		if len(group.UnreadyMembers) != 0 {
			deferred := make([]MatchingGroupEvaluationResult, len(requestedGroups))
			for index, current := range requestedGroups {
				deferred[index] = MatchingGroupEvaluationResult{GroupID: current.ID, Decision: MatchingDecisionDeferred, Reason: "requested scope contains an unready group; no partial publication is allowed"}
			}
			prepared.Results = deferred
			return prepared, ErrMatchingEvaluationDeferred
		}
	}
	captures, err := evaluator.readMatchingWitnessCaptures(ctx, grouping, requestedGroups)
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
	for _, group := range requestedGroups {
		for _, member := range group.Members {
			memberIDs[member] = true
		}
	}
	releaseSet, querySet := make(map[string]bool), make(map[string]bool)
	for member := range memberIDs {
		releases, ok := scope.ReleaseKeysByFile[member]
		if !ok || !canonicalMatchingReleaseKeys(releases) {
			return prepared, fmt.Errorf("matching evaluation requires sorted explicit release keys for every group member")
		}
		for _, key := range releases {
			releaseSet[key] = true
		}
		keys, ok := scope.SearchKeysByFile[member]
		if !ok || keys.Release == "" || keys.Recording == "" {
			return prepared, fmt.Errorf("matching evaluation requires exactly one release and recording search key per group member")
		}
		querySet[keys.Release], querySet[keys.Recording] = true, true
	}
	providerSnapshot, err := evaluator.provider.GetMusicBrainzMatchingSnapshot(ctx,
		musicBrainzEndpoint(config), config.Identity,
		sortedMatchingKeys(releaseSet), sortedMatchingKeys(querySet))
	if err != nil {
		return prepared, err
	}
	var acoustIDSnapshot persistence.AcoustIDCachedResponseSnapshot
	acoustIDScores := make(map[MatchingAcoustIDKey]float64)
	acoustIDInputs := make(map[uuid.UUID][]persistence.IncomingMatchAcoustIDSourceInputFence)
	acoustIDDiagnostics := make(map[uuid.UUID]string)
	if len(scope.AcoustIDKeysByFile) != 0 {
		reader, ok := evaluator.provider.(matchingAcoustIDSnapshotReader)
		if !ok {
			return prepared, fmt.Errorf("matching evaluation AcoustID cache reader is unavailable")
		}
		keys := make(map[string]bool)
		for _, key := range scope.AcoustIDKeysByFile {
			keys[key] = true
		}
		acoustIDSnapshot, err = reader.GetAcoustIDMatchingSnapshot(ctx, sortedMatchingKeys(keys))
		if err != nil {
			return prepared, err
		}
		for fileID, key := range scope.AcoustIDKeysByFile {
			memberCaptures := allCapturesForMember(captures, fileID)
			matched := false
			consistent := len(memberCaptures) != 0
			var first persistence.IncomingGroupingCapture
			for index, capture := range memberCaptures {
				requestKey, keyErr := persistence.AcoustIDRequestCacheKeyForCapture(capture)
				if keyErr != nil {
					return prepared, fmt.Errorf("matching evaluation AcoustID source input is incomplete: %w", keyErr)
				}
				if requestKey == key {
					matched = true
				}
				if index == 0 {
					first = capture
				} else if !persistence.SameAcoustIDFingerprintIdentity(first, capture) {
					consistent = false
				}
				acoustIDInputs[fileID] = append(acoustIDInputs[fileID], persistence.IncomingMatchAcoustIDSourceInputFence{Capture: capture, RequestCacheKey: requestKey})
			}
			if !matched {
				return prepared, fmt.Errorf("matching evaluation AcoustID cache key does not match any current selected fingerprint input")
			}
			if !consistent {
				acoustIDDiagnostics[fileID] = "shared source locations have conflicting selected fingerprint identities; AcoustID evidence was not applied"
			}
			response := acoustIDSnapshot.Responses[key]
			if response == nil || !consistent {
				continue
			}
			var cached acoustIDCachedResponse
			if err := json.Unmarshal(response.Payload, &cached); err != nil {
				return prepared, fmt.Errorf("decode cached AcoustID response: %w", err)
			}
			if !cached.Available {
				continue
			}
			for _, release := range providerSnapshot.Releases {
				for _, track := range release.Tracks {
					id := track.RecordingProviderKey
					if score := acoustid.MaxScoreForRecording(acoustid.LookupResult{Available: true, Matches: cached.Results}, id); score != nil {
						k := MatchingAcoustIDKey{FileID: fileID, RecordingID: id}
						if old, ok := acoustIDScores[k]; !ok || *score > old {
							acoustIDScores[k] = *score
						}
					}
				}
			}
		}
	}
	results, err := EvaluateMatchingSnapshot(ctx, MatchingEvaluationSnapshot{
		Grouping: grouping, Captures: captures, Provider: providerSnapshot,
		RequestedGroupIDs: scope.GroupIDs, ReleaseKeysByFile: scope.ReleaseKeysByFile, SearchKeysByFile: scope.SearchKeysByFile,
		acoustIDScores: acoustIDScores, acoustIDResponses: acoustIDSnapshot.Responses, acoustIDKeysByFile: scope.AcoustIDKeysByFile,
		acoustIDSourceInputs: acoustIDInputs, acoustIDDiagnostics: acoustIDDiagnostics,
	})
	if err != nil {
		return prepared, err
	}
	if len(results) == 0 {
		return prepared, fmt.Errorf("matching evaluation produced no groups")
	}
	for _, result := range results {
		if result.Decision == MatchingDecisionDeferred {
			prepared.Results = results
			return prepared, ErrMatchingEvaluationDeferred
		}
	}
	combined, err := combineMatchingGroupResults(results, providerSnapshot, sortedMatchingKeys(releaseSet), sortedMatchingKeys(querySet))
	if err != nil {
		return prepared, err
	}
	if err := validateMatchingPlanQueryScope(scope, combined); err != nil {
		return prepared, err
	}
	prepared.Results = results
	prepared.evaluation = combined
	return prepared, nil
}

func exactMatchingEvaluationScope(scope MatchingEvaluationQueryScope, groups []IncomingGroup) (MatchingEvaluationQueryScope, error) {
	memberIDs := make(map[uuid.UUID]struct{})
	for _, group := range groups {
		for _, member := range group.Members {
			memberIDs[member] = struct{}{}
		}
		for _, member := range group.UnreadyMembers {
			memberIDs[member] = struct{}{}
		}
	}
	if len(scope.ReleaseKeysByFile) != len(memberIDs) || len(scope.SearchKeysByFile) != len(memberIDs) {
		return MatchingEvaluationQueryScope{}, fmt.Errorf("matching evaluation query scope must cover exactly the selected group members")
	}
	copyScope := MatchingEvaluationQueryScope{
		GroupIDs:           append([]uuid.UUID(nil), scope.GroupIDs...),
		ReleaseKeysByFile:  make(map[uuid.UUID][]string, len(memberIDs)),
		SearchKeysByFile:   make(map[uuid.UUID]MatchingSearchKeys, len(memberIDs)),
		AcoustIDKeysByFile: make(map[uuid.UUID]string),
	}
	for member := range memberIDs {
		releases, releaseOK := scope.ReleaseKeysByFile[member]
		keys, searchOK := scope.SearchKeysByFile[member]
		if !releaseOK || !searchOK {
			return MatchingEvaluationQueryScope{}, fmt.Errorf("matching evaluation requires explicit query identities for every selected file")
		}
		copyScope.ReleaseKeysByFile[member] = append([]string{}, releases...)
		copyScope.SearchKeysByFile[member] = keys
		if key, ok := scope.AcoustIDKeysByFile[member]; ok {
			if key == "" {
				return MatchingEvaluationQueryScope{}, fmt.Errorf("matching evaluation AcoustID cache key must be non-empty")
			}
			copyScope.AcoustIDKeysByFile[member] = key
		}
	}
	for member := range scope.AcoustIDKeysByFile {
		if _, ok := memberIDs[member]; !ok {
			return MatchingEvaluationQueryScope{}, fmt.Errorf("matching evaluation AcoustID scope contains an unselected member")
		}
	}
	return copyScope, nil
}

func validateMatchingPlanQueryScope(scope MatchingEvaluationQueryScope, evaluation persistence.IncomingMatchEvaluation) error {
	memberGroups := make(map[uuid.UUID]map[uuid.UUID]struct{}, len(evaluation.Groups))
	expectedReleaseKeys := make(map[string]struct{})
	expectedQueryKeys := make(map[string]struct{})
	selectedMembers := 0
	for _, group := range evaluation.Groups {
		members := make(map[uuid.UUID]struct{}, len(group.Members))
		for _, member := range group.Members {
			members[member.FileMemberID] = struct{}{}
		}
		memberGroups[group.GroupID] = members
		selectedMembers += len(members)
	}
	if len(scope.ReleaseKeysByFile) != selectedMembers || len(scope.SearchKeysByFile) != selectedMembers {
		return fmt.Errorf("publish matching evaluation: admitted query scope does not cover exactly the evaluated members")
	}
	for memberID, key := range scope.AcoustIDKeysByFile {
		if key == "" || !matchingQueryScopeContainsMember(memberGroups, memberID) {
			return fmt.Errorf("publish matching evaluation: admitted AcoustID scope contains an invalid member or key")
		}
	}
	if len(evaluation.Provider.AcoustIDSources) != len(scope.AcoustIDKeysByFile) {
		return fmt.Errorf("publish matching evaluation: AcoustID source fences do not cover exactly the admitted scope")
	}
	sourceByMember := make(map[uuid.UUID]persistence.IncomingMatchAcoustIDSourceFence, len(evaluation.Provider.AcoustIDSources))
	for _, source := range evaluation.Provider.AcoustIDSources {
		key, scoped := scope.AcoustIDKeysByFile[source.FileMemberID]
		if !scoped || source.CacheKey != key {
			return fmt.Errorf("publish matching evaluation: AcoustID source fence is outside admitted scope")
		}
		if _, duplicate := sourceByMember[source.FileMemberID]; duplicate {
			return fmt.Errorf("publish matching evaluation: AcoustID source fence repeats a member")
		}
		sourceByMember[source.FileMemberID] = source
	}
	for memberID, releases := range scope.ReleaseKeysByFile {
		keys, ok := scope.SearchKeysByFile[memberID]
		if !ok || keys.Release == "" || keys.Recording == "" {
			return fmt.Errorf("publish matching evaluation: admitted search identity is missing")
		}
		for index, key := range releases {
			if key == "" || index > 0 && releases[index-1] >= key {
				return fmt.Errorf("publish matching evaluation: admitted release identities are not canonical")
			}
			expectedReleaseKeys[key] = struct{}{}
		}
		expectedQueryKeys[keys.Release] = struct{}{}
		expectedQueryKeys[keys.Recording] = struct{}{}
	}
	for memberID := range scope.SearchKeysByFile {
		if !matchingQueryScopeContainsMember(memberGroups, memberID) {
			return fmt.Errorf("publish matching evaluation: admitted query scope contains an unselected member")
		}
	}
	for _, group := range evaluation.Groups {
		var evidence struct {
			Files []struct {
				FileMemberID      uuid.UUID       `json:"file_member_id"`
				ReleaseQueryKey   string          `json:"release_query_key"`
				RecordingQueryKey string          `json:"recording_query_key"`
				AcoustIDEvidence  json.RawMessage `json:"acoustid_cache_evidence"`
			} `json:"files"`
		}
		if err := json.Unmarshal(group.Evidence, &evidence); err != nil || len(evidence.Files) != len(group.Members) {
			return fmt.Errorf("publish matching evaluation: group evidence does not verify the admitted query scope")
		}
		seen := make(map[uuid.UUID]struct{}, len(evidence.Files))
		groupMembers := memberGroups[group.GroupID]
		for _, file := range evidence.Files {
			if _, belongsToGroup := groupMembers[file.FileMemberID]; !belongsToGroup {
				return fmt.Errorf("publish matching evaluation: group evidence contains a member from another group")
			}
			keys, ok := scope.SearchKeysByFile[file.FileMemberID]
			if !ok || keys.Release == "" || keys.Recording == "" || keys.Release != file.ReleaseQueryKey || keys.Recording != file.RecordingQueryKey {
				return fmt.Errorf("publish matching evaluation: evaluated query identity differs from admitted scope")
			}
			if _, duplicate := seen[file.FileMemberID]; duplicate {
				return fmt.Errorf("publish matching evaluation: group evidence repeats a member")
			}
			acoustIDKey, scoped := scope.AcoustIDKeysByFile[file.FileMemberID]
			if scoped && len(file.AcoustIDEvidence) == 0 {
				return fmt.Errorf("publish matching evaluation: scoped AcoustID evidence field is missing")
			}
			if !scoped && len(file.AcoustIDEvidence) != 0 && string(file.AcoustIDEvidence) != "null" {
				return fmt.Errorf("publish matching evaluation: AcoustID evidence is outside admitted scope")
			}
			if scoped && len(file.AcoustIDEvidence) != 0 && string(file.AcoustIDEvidence) != "null" {
				var actual struct {
					CacheKey         string `json:"cache_key"`
					AcceptedRevision string `json:"accepted_revision"`
					Diagnostic       string `json:"diagnostic"`
				}
				if err := json.Unmarshal(file.AcoustIDEvidence, &actual); err != nil {
					return fmt.Errorf("publish matching evaluation: AcoustID evidence differs from admitted key")
				}
				if actual.Diagnostic != "" {
					if actual.CacheKey != "" || actual.AcceptedRevision != "" {
						return fmt.Errorf("publish matching evaluation: diagnostic AcoustID evidence contains a score reference")
					}
					for _, fence := range evaluation.Provider.AcoustID {
						if fence.FileMemberID == file.FileMemberID {
							return fmt.Errorf("publish matching evaluation: diagnostic AcoustID evidence has a response fence")
						}
					}
					if _, ok := sourceByMember[file.FileMemberID]; !ok {
						return fmt.Errorf("publish matching evaluation: diagnostic AcoustID evidence lacks a source fence")
					}
					seen[file.FileMemberID] = struct{}{}
					continue
				}
				if actual.CacheKey != acoustIDKey || actual.AcceptedRevision == "" {
					return fmt.Errorf("publish matching evaluation: AcoustID evidence differs from admitted key")
				}
				source, ok := sourceByMember[file.FileMemberID]
				if !ok || source.ExpectedAcceptedRevision == nil || *source.ExpectedAcceptedRevision != actual.AcceptedRevision {
					return fmt.Errorf("publish matching evaluation: AcoustID evidence differs from source revision fence")
				}
				fenced := false
				for _, fence := range evaluation.Provider.AcoustID {
					if fence.FileMemberID == file.FileMemberID && fence.CacheKey == acoustIDKey && fence.AcceptedRevision == actual.AcceptedRevision {
						fenced = true
					}
				}
				if !fenced {
					return fmt.Errorf("publish matching evaluation: AcoustID evidence is not fenced by accepted response")
				}
			}
			if scoped && string(file.AcoustIDEvidence) == "null" {
				source, ok := sourceByMember[file.FileMemberID]
				if !ok || source.ExpectedAcceptedRevision != nil {
					return fmt.Errorf("publish matching evaluation: absent AcoustID evidence disagrees with source revision fence")
				}
				for _, fence := range evaluation.Provider.AcoustID {
					if fence.FileMemberID == file.FileMemberID {
						return fmt.Errorf("publish matching evaluation: absent AcoustID evidence has an unexpected cache fence")
					}
				}
			}
			seen[file.FileMemberID] = struct{}{}
		}
		if len(seen) != len(memberGroups[group.GroupID]) {
			return fmt.Errorf("publish matching evaluation: group evidence omits an evaluated member")
		}
	}
	for _, fence := range evaluation.Provider.AcoustID {
		if key, ok := scope.AcoustIDKeysByFile[fence.FileMemberID]; !ok || key != fence.CacheKey {
			return fmt.Errorf("publish matching evaluation: AcoustID response fence is outside admitted scope")
		}
	}
	for _, fence := range evaluation.Provider.AcoustIDSources {
		if fence.ExpectedAcceptedRevision == nil {
			continue
		}
		found := false
		for _, response := range evaluation.Provider.AcoustID {
			if response.FileMemberID == fence.FileMemberID && response.CacheKey == fence.CacheKey && response.AcceptedRevision == *fence.ExpectedAcceptedRevision {
				found = true
				break
			}
		}
		// Diagnostics intentionally do not apply the accepted response to scoring.
		if !found {
			for _, group := range evaluation.Groups {
				var evidence struct {
					Files []struct {
						FileMemberID uuid.UUID `json:"file_member_id"`
						Evidence     struct {
							Diagnostic string `json:"diagnostic"`
						} `json:"acoustid_cache_evidence"`
					} `json:"files"`
				}
				_ = json.Unmarshal(group.Evidence, &evidence)
				for _, file := range evidence.Files {
					if file.FileMemberID == fence.FileMemberID && file.Evidence.Diagnostic != "" {
						found = true
					}
				}
			}
		}
		if !found {
			return fmt.Errorf("publish matching evaluation: source revision lacks matching response evidence")
		}
	}
	queryRevisions := evaluation.Provider.CacheRevisions
	if len(queryRevisions) != len(expectedQueryKeys) {
		return fmt.Errorf("publish matching evaluation: cached query revisions differ from admitted search scope")
	}
	for key := range expectedQueryKeys {
		if _, ok := queryRevisions[key]; !ok {
			return fmt.Errorf("publish matching evaluation: cached query revisions omit an admitted search key")
		}
	}
	if len(expectedReleaseKeys) != len(evaluation.Provider.ReleaseKeys) {
		return fmt.Errorf("publish matching evaluation: inspected releases differ from admitted scope")
	}
	for _, key := range evaluation.Provider.ReleaseKeys {
		if _, ok := expectedReleaseKeys[key]; !ok {
			return fmt.Errorf("publish matching evaluation: inspected release differs from admitted scope")
		}
	}
	return nil
}

func matchingQueryScopeContainsMember(memberGroups map[uuid.UUID]map[uuid.UUID]struct{}, memberID uuid.UUID) bool {
	for _, members := range memberGroups {
		if _, ok := members[memberID]; ok {
			return true
		}
	}
	return false
}
