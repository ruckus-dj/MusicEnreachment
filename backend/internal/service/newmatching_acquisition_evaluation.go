package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// prepareManualSealed evaluates a manual review scope from an already accepted
// provider snapshot. It is the schema-1 manual path: the selected group's
// captures come from the grouping witnesses, and the supplied release graph is
// scored with the current provider snapshot and configuration.
func (evaluator *MatchingEvaluationService) prepareManualSealed(
	ctx context.Context,
	groupIDs []uuid.UUID,
	releaseIDs []string,
	evidenceCacheKeysByFile map[domain.MediaVariantID][]string,
	providerSnapshot persistence.ProviderMatchingSnapshot,
) (PreparedMatchingEvaluation, error) {
	var prepared PreparedMatchingEvaluation
	if evaluator == nil || evaluator.groups == nil || evaluator.captures == nil || evaluator.results == nil || evaluator.config == nil {
		return prepared, fmt.Errorf("matching evaluation dependencies are unavailable")
	}
	if len(groupIDs) == 0 || len(releaseIDs) > 10 {
		return prepared, fmt.Errorf("sealed matching evaluation scope is invalid")
	}
	expected, err := captureMatchingEvaluationRevisions(ctx, groupIDs, evaluator.results)
	if err != nil {
		return prepared, err
	}
	prepared.ExpectedRevisions = expected
	grouping, err := evaluator.groups.Snapshot(ctx)
	if err != nil {
		return prepared, err
	}
	groups, err := requestedMatchingGroups(grouping.Groups, groupIDs)
	if err != nil {
		return prepared, err
	}
	for _, group := range groups {
		if len(group.UnreadyMembers) != 0 {
			return prepared, ErrMatchingEvaluationDeferred
		}
	}
	captures, err := evaluator.readMatchingWitnessCaptures(ctx, grouping, groups)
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
	memberIDs := make(map[domain.MediaVariantID]bool)
	for _, group := range groups {
		for _, member := range group.Members {
			id, ok := member.MediaID()
			if !ok {
				return prepared, fmt.Errorf("matching requires confirmed members")
			}
			memberIDs[id] = true
		}
	}
	if len(evidenceCacheKeysByFile) != len(memberIDs) {
		return prepared, fmt.Errorf("sealed matching evaluation response provenance does not cover its members")
	}
	releaseSet, evidenceSet := make(map[string]bool), make(map[string]bool)
	for _, releaseID := range releaseIDs {
		id, parseErr := uuid.Parse(releaseID)
		if parseErr != nil || id.String() != releaseID {
			return prepared, fmt.Errorf("sealed matching evaluation contains an invalid release identity")
		}
		releaseSet[releaseID] = true
	}
	for fileID, keys := range evidenceCacheKeysByFile {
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
	releaseKeys, evidenceKeys := sortedMatchingKeys(releaseSet), sortedMatchingKeys(evidenceSet)
	if len(providerSnapshot.Releases) != len(releaseKeys) {
		return prepared, fmt.Errorf("sealed matching release graph is incomplete")
	}
	for index, release := range providerSnapshot.Releases {
		if release.ProviderKey != releaseKeys[index] {
			return prepared, fmt.Errorf("sealed matching release graph differs from selected catalog identities")
		}
	}
	releasesByFile := make(map[domain.MediaVariantID][]string, len(memberIDs))
	searchKeysByFile := make(map[domain.MediaVariantID]MatchingSearchKeys, len(memberIDs))
	for id := range memberIDs {
		releasesByFile[id] = append([]string(nil), releaseKeys...)
		searchKeysByFile[id] = MatchingSearchKeys{}
	}
	runtime, err := evaluator.config.ReadRuntimeSettings(ctx)
	if err != nil {
		return prepared, err
	}
	results, err := EvaluateMatchingSnapshot(ctx, MatchingEvaluationSnapshot{
		releaseReader: evaluator.releaseReader,
		Grouping:      grouping, Captures: captures, Provider: providerSnapshot,
		RequestedGroupIDs: groupIDs, ReleaseKeysByFile: releasesByFile, SearchKeysByFile: searchKeysByFile,
		allowMissingSearchKeys: true, manual: true, layoutThreshold: &runtime.MatchingPairThreshold,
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
	combined, err := combineMatchingGroupResults(results, providerSnapshot, releaseKeys, evidenceKeys)
	if err != nil {
		return prepared, err
	}
	combined.ScopeVersion = 4
	combined.Provider.ObservedProjection = providerSnapshot.ObservedProjection
	prepared.Results, prepared.evaluation = results, combined
	return prepared, nil
}
