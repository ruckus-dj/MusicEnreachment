package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// RankCurrentFallbackReleases returns the complete direct release universe in
// canonical order. Search rank does not limit or order the scoring universe.
func RankCurrentFallbackReleases(_ []persistence.IncomingGroupingCapture, releases []catalogdb.MatchingRelease) ([]string, error) {
	keys := make([]string, 0, len(releases))
	for _, release := range releases {
		keys = append(keys, release.ProviderKey)
	}
	slices.Sort(keys)
	return keys, nil
}

type CurrentFallbackLayout struct {
	StageIndex int
	Layout     MatchingLayoutStage
}

// CalculateCurrentFallbackLayout scores each distinct release once, after
// exhausting the accepted query plan. A stage is provenance, not a rank.
func CalculateCurrentFallbackLayout(ctx context.Context, input persistence.CurrentFallbackCalculationInput) (CurrentFallbackLayout, error) {
	result := CurrentFallbackLayout{
		StageIndex: -1,
		Layout: MatchingLayoutStage{PolicyVersion: MatchingLayoutPolicyVersion, PairThreshold: input.Target.PairThreshold,
			Decision: MatchingLayoutSelection{Status: MatchingLayoutSelectionNone}},
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !input.Exhausted || len(input.Stages) == 0 {
		return result, nil
	}

	keys := make([]string, 0)
	releases := make([]catalogdb.MatchingRelease, 0)
	releaseIndex := make(map[string]int)
	firstStage := make(map[string]int)
	for _, stage := range input.Stages {
		stageKeys := stage.Fact.Result.ReleaseIDs
		expected := make(map[string]bool, len(stageKeys))
		for _, key := range stageKeys {
			if expected[key] {
				return result, fmt.Errorf("repeated fallback stage release %q", key)
			}
			expected[key] = true
		}
		for _, release := range stage.Projection.Releases {
			key := release.ProviderKey
			if !expected[key] {
				return result, fmt.Errorf("unexpected or repeated hydrated fallback stage release %q", key)
			}
			delete(expected, key)
			if !release.Complete {
				result.Layout.Decision.Status = MatchingLayoutSelectionIndeterminate
				result.Layout.Decision.Reason = "a fallback edition has no complete hydrated tracklist"
				return result, nil
			}
			if index, exists := releaseIndex[key]; exists {
				if release.ID != releases[index].ID {
					return result, fmt.Errorf("inconsistent hydrated fallback release identity %q", key)
				}
				firstStage[key] = min(firstStage[key], stage.Index)
				continue
			}
			releaseIndex[key] = len(releases)
			firstStage[key] = stage.Index
			keys = append(keys, key)
			releases = append(releases, release)
		}
		if len(expected) != 0 {
			result.Layout.Decision.Status = MatchingLayoutSelectionIndeterminate
			result.Layout.Decision.Reason = "a fallback edition has no complete hydrated tracklist"
			return result, nil
		}
	}
	captures, threshold := input.Target.ScoringCaptures, input.Target.PairThreshold
	layout, err := calculateMatchingLayoutUniverse(
		ctx, captures, keys, releases, threshold,
		func() ([]MatchingInput, error) { return scoreFallbackReleases(ctx, captures, releases) },
		func(ctx context.Context, input MatchingGroupEvaluationInput) (MatchingLayoutSelection, error) {
			return SelectGlobalMatchingLayout(ctx, input, threshold)
		},
	)
	if err != nil {
		return result, err
	}
	if layout.Decision.Status == MatchingLayoutSelectionSelected {
		result.StageIndex = firstStage[layout.Decision.ReleaseID]
	}
	result.Layout = layout
	return result, nil
}

// CurrentFallbackTerminalResult prepares the typed handoff; only the common
// result publisher may settle a terminal result or admit its apply.
func CurrentFallbackTerminalResult(input persistence.CurrentFallbackCalculationInput, scored CurrentFallbackLayout) (persistence.CurrentFallbackCalculationResult, error) {
	layout := scored.Layout
	result := persistence.CurrentFallbackCalculationResult{
		MemberIDs: []uuid.UUID{},
		Witness: persistence.CurrentFallbackInputV1{
			ActiveGroupRevision: input.Target.Witness.ActiveGroupRevision,
			TargetSHA256:        input.Target.Witness.TargetSHA256, PlanSHA256: input.PlanSHA256,
			ScoredStages: []persistence.CurrentFallbackScoredStageV1{},
		},
	}
	switch {
	case layout.Decision.Status == MatchingLayoutSelectionIndeterminate:
		return result, fmt.Errorf("current fallback layout was indeterminate")
	case !input.Exhausted:
		return result, fmt.Errorf("current fallback layout did not reach a terminal disposition")
	case len(input.Stages) == 0:
		result.Witness.Completion = "no_query"
	case layout.Decision.FullEdition:
		result.Witness.Completion = "full_edition"
	default:
		result.Witness.Completion = "exhausted"
		last := input.Stages[len(input.Stages)-1]
		result.Witness.TerminalInventory = &persistence.CurrentFallbackInventoryV1{
			StageIndex: last.Index, ReleaseIDs: append([]string{}, last.Fact.Result.ReleaseIDs...),
		}
	}
	view, err := incomingFilesFromCaptures(input.Target.ScoringCaptures)
	if err != nil {
		return result, err
	}
	for _, file := range view.Files {
		result.MemberIDs = append(result.MemberIDs, file.VariantID)
	}
	var selected []catalogdb.MatchingRelease
	for _, stage := range input.Stages {
		result.Witness.ScoredStages = append(result.Witness.ScoredStages, stage.Witness)
		if stage.Index == scored.StageIndex {
			selected = stage.Projection.Releases
		}
	}
	core := matchingLayoutReviewCore(selected, nil, layout)
	decision := MatchingEvaluationDecision{
		Version: matchingDecisionVersion, GroupID: input.Target.GroupID, PolicyVersion: matching.MatchingPolicyVersion,
		Outcome: core.Outcome, Assignments: []MatchingDecisionAssignment{},
	}
	if layout.ProviderReleaseID != nil {
		result.Witness.SelectedStageIndex = &scored.StageIndex
		decision.SelectedRelease = &MatchingDecisionSelectedRelease{
			ProviderReleaseID: *layout.ProviderReleaseID, ProviderReleaseKey: layout.Decision.ReleaseID,
		}
		decision.Assignments = matchingLayoutReviewAssignments(selected, layout)
		if len(decision.Assignments) != len(layout.Assignments) {
			return result, fmt.Errorf("current fallback result omitted selected assignments")
		}
		decision.SplitLeftovers = layout.SplitLeftovers
	}
	result.Evidence, err = json.Marshal(map[string]any{
		"schema_version": 1, "group_decision": core.Decision, "decision_reason": core.Reason,
		"selected_release_key": layout.Decision.ReleaseID, "evaluation_decision": decision,
		"fallback_full_edition": layout.Decision.FullEdition,
	})
	return result, err
}
