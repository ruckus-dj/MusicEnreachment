package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// RankCurrentFallbackReleases ranks every direct release card without
// calculating assignments or needing any recording cards.
func RankCurrentFallbackReleases(captures []persistence.IncomingGroupingCapture, releases []persistence.MatchingRelease) ([]string, error) {
	headers := make([]MatchingReleaseHeader, 0, len(releases))
	for _, release := range releases {
		header, err := matchingCanonicalReleaseHeader(release.ProviderKey, release.Fields)
		if err != nil {
			return nil, err
		}
		headers = append(headers, header)
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return nil, err
	}
	return RankMatchingReleaseShortlist(members, headers)
}

type CurrentFallbackLayout struct {
	StageIndex int
	Layout     MatchingLayoutStage
}

// CalculateCurrentFallbackLayout scores the current stage, or at exhaustion
// re-evaluates all accepted stages. Only a full edition can stop retrieval.
// Make the best second-pass layout eligible only after all stages have failed
// the first pass under the current inputs.
func CalculateCurrentFallbackLayout(ctx context.Context, input persistence.CurrentFallbackCalculationInput) (CurrentFallbackLayout, error) {
	result := CurrentFallbackLayout{
		StageIndex: -1,
		Layout: MatchingLayoutStage{PolicyVersion: MatchingLayoutPolicyVersion, PairThreshold: input.Target.PairThreshold,
			Decision: MatchingLayoutSelection{Status: MatchingLayoutSelectionNone}},
	}
	if len(input.Stages) == 0 && !input.Exhausted {
		return result, fmt.Errorf("current fallback calculation has no accepted stage")
	}
	scores := make([]func() ([]MatchingInput, error), 0, len(input.Stages))
	var firstPass *CurrentFallbackLayout
	for _, stage := range input.Stages {
		score := scoreCurrentFallbackStage(ctx, input.Target.ScoringCaptures, stage)
		scores = append(scores, score)
		layout, err := calculateCurrentFallbackStage(ctx, input.Target.ScoringCaptures, input.Target.PairThreshold,
			stage.Shortlist, stage.Projection.Releases, score, false)
		if err != nil {
			return result, err
		}
		if firstPass == nil && (layout.Decision.Status == MatchingLayoutSelectionIndeterminate || layout.Decision.FullEdition) {
			decided := CurrentFallbackLayout{StageIndex: stage.Index, Layout: layout}
			if !input.Exhausted {
				return decided, nil
			}
			firstPass = &decided
		}
	}
	if firstPass != nil {
		return *firstPass, nil
	}
	if !input.Exhausted {
		return result, nil
	}
	for i, stage := range input.Stages {
		layout, err := calculateCurrentFallbackStage(ctx, input.Target.ScoringCaptures, input.Target.PairThreshold,
			stage.Shortlist, stage.Projection.Releases, scores[i], true)
		if err != nil {
			return result, err
		}
		if layout.Decision.Status == MatchingLayoutSelectionIndeterminate {
			return CurrentFallbackLayout{StageIndex: stage.Index, Layout: layout}, nil
		}
		if layout.Decision.Status == MatchingLayoutSelectionSelected && betterFallbackPartial(layout.Decision, result.Layout.Decision) {
			result = CurrentFallbackLayout{StageIndex: stage.Index, Layout: layout}
		}
	}
	return result, nil
}

func betterFallbackPartial(a, b MatchingLayoutSelection) bool {
	if b.Status != MatchingLayoutSelectionSelected {
		return true
	}
	order := a.exactScore.Cmp(b.exactScore) // Every partial covers the same current source members.
	return order > 0 || order == 0 && a.ReleaseID < b.ReleaseID
}

func calculateCurrentFallbackStage(
	ctx context.Context, captures []persistence.IncomingGroupingCapture, threshold float64,
	shortlist []string, releases []persistence.MatchingRelease, score func() ([]MatchingInput, error), secondPass bool,
) (MatchingLayoutStage, error) {
	return calculateMatchingLayoutStageWithSelection(ctx, captures, shortlist, releases, threshold, score,
		func(ctx context.Context, input MatchingGroupEvaluationInput) (MatchingLayoutSelection, error) {
			if secondPass {
				return SelectMatchingLayout(ctx, input, threshold)
			}
			return selectIncomingMatchingLayout(ctx, input, threshold, MatchingLayoutSelectionOptions{
				SplitEligible: matchingLayoutSplitEligible(input.ReleaseLayouts, input.Inputs),
			}, false)
		})
}

func scoreCurrentFallbackStage(ctx context.Context, captures []persistence.IncomingGroupingCapture, stage persistence.CurrentFallbackStageInput) func() ([]MatchingInput, error) {
	var edges []MatchingInput
	var scored bool
	return func() ([]MatchingInput, error) {
		if scored {
			return edges, nil
		}
		fact := stage.Fact
		var err error
		edges, err = scoreFallbackReleases(ctx, captures, fact.Result.Kind, fact.Stage.Query, stage.Projection.Releases,
			func(releaseKey string) (map[string]map[string]persistence.MatchingSearchScore, error) {
				return map[string]map[string]persistence.MatchingSearchScore{
					fact.Stage.Query: currentFallbackSearchScores(fact.Result, releaseKey),
				}, nil
			})
		scored = err == nil
		return edges, err
	}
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
	case len(input.Stages) == 0 && input.Exhausted:
		result.Witness.Completion = "no_query"
	case input.Exhausted:
		result.Witness.Completion = "exhausted"
		last := input.Stages[len(input.Stages)-1]
		result.Witness.TerminalInventory = &persistence.CurrentFallbackInventoryV1{
			StageIndex: last.Index, ReleaseIDs: append([]string{}, last.Fact.Result.ReleaseIDs...),
		}
	case layout.Decision.FullEdition:
		result.Witness.Completion = "full_edition"
	default:
		return result, fmt.Errorf("current fallback layout did not reach a terminal disposition")
	}
	view, err := incomingFilesFromCaptures(input.Target.ScoringCaptures)
	if err != nil {
		return result, err
	}
	for _, file := range view.Files {
		result.MemberIDs = append(result.MemberIDs, file.VariantID)
	}
	var selected []persistence.MatchingRelease
	for _, stage := range input.Stages {
		result.Witness.ScoredStages = append(result.Witness.ScoredStages, stage.Witness)
		if stage.Index == scored.StageIndex {
			selected = stage.Projection.Releases
		}
	}
	core := matchingLayoutReviewCore(selected, nil, layout)
	decision := MatchingEvaluationDecision{
		Version: matchingDecisionVersion, GroupID: input.Target.GroupID, PolicyVersion: MatchingPolicyVersion,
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

func currentFallbackSearchScores(result persistence.MatchingFallbackUniverse, releaseKey string) map[string]persistence.MatchingSearchScore {
	scores := make(map[string]persistence.MatchingSearchScore)
	if result.Kind == "provider_release_lookup" {
		return scores
	}
	for _, hit := range result.Hits {
		if result.Kind == "provider_release_search" && hit.ID != releaseKey ||
			result.Kind == "provider_recording_search" && !slices.Contains(hit.ReleaseIDs, releaseKey) {
			continue
		}
		value := persistence.MatchingSearchScore{}
		if hit.Score != nil {
			value.Present, value.Value = true, *hit.Score
		}
		scores[hit.ID] = value
	}
	return scores
}
