package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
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
	ScoreKey   string
	StageIndex int
	Layout     MatchingLayoutStage
	reserved   bool
}

// CalculateCurrentFallbackLayout scores each distinct release once, after
// exhausting the accepted query plan. A stage is provenance, not a rank.
func CalculateCurrentFallbackLayout(ctx context.Context, input persistence.CurrentFallbackCalculationInput) (CurrentFallbackLayout, error) {
	return calculateCurrentFallbackLayout(ctx, input, nil, nil)
}

// A confirmed empty universe has its own key. Missing stages or hydration
// cannot prove that the inputs of a pending calculation have changed.
func currentFallbackScoreInputs(ctx context.Context, input persistence.CurrentFallbackCalculationInput) (catalog.Candidates, string, error) {
	var candidates catalog.Candidates
	if err := ctx.Err(); err != nil || !input.Exhausted {
		return candidates, "", err
	}
	if len(input.Stages) > 0 {
		provider := mbcatalog.Catalog{Stages: input.Stages}
		var err error
		candidates, err = provider.Candidates(ctx, persistence.MatchingMembersFromCaptures(input.Target.ScoringCaptures), domain.CacheOnly)
		if err != nil {
			return candidates, "", err
		}
	}
	key, err := automaticScoreKey(input.Target.ScoringCaptures, candidates, input.Target.PairThreshold)
	return candidates, key, err
}

func currentFallbackScoreKey(ctx context.Context, input persistence.CurrentFallbackCalculationInput) (string, error) {
	_, key, err := currentFallbackScoreInputs(ctx, input)
	if errors.Is(err, mbcatalog.ErrCacheMiss) {
		return "", nil
	}
	return key, err
}

func calculateCurrentFallbackLayout(ctx context.Context, input persistence.CurrentFallbackCalculationInput, reserve func(string) error, pending *persistence.ArtistScoreDecision) (CurrentFallbackLayout, error) {
	result := CurrentFallbackLayout{
		StageIndex: -1,
		Layout: MatchingLayoutStage{PairThreshold: input.Target.PairThreshold,
			Decision: MatchingLayoutSelection{Status: MatchingLayoutSelectionNone}},
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if pending == nil && (!input.Exhausted || len(input.Stages) == 0) {
		return result, nil
	}

	candidates, key, err := currentFallbackScoreInputs(ctx, input)
	if errors.Is(err, mbcatalog.ErrCacheMiss) {
		if pending != nil {
			return result, persistence.ErrCurrentFallbackCalculationInputsChanged
		}
		result.Layout.Decision.Status = MatchingLayoutSelectionIndeterminate
		result.Layout.Decision.Reason = "a fallback edition has no complete hydrated tracklist"
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.ScoreKey = key
	if pending != nil {
		err := result.restore(candidates, *pending)
		return result, err
	}
	if reserve != nil && result.ScoreKey != "" && len(candidates.Layouts) > 0 {
		if err := reserve(result.ScoreKey); err != nil {
			return result, err
		}
		result.reserved = true
	}
	layout, err := CalculateMatchingLayoutStage(ctx, input.Target.ScoringCaptures, candidates, nil, input.Target.PairThreshold)
	if err != nil {
		return result, err
	}
	if layout.Decision.Status == MatchingLayoutSelectionSelected {
		result.StageIndex = candidates.FirstStage[layout.Decision.ReleaseID]
	}
	result.Layout = layout
	return result, nil
}

func (result *CurrentFallbackLayout) restore(candidates catalog.Candidates, saved persistence.ArtistScoreDecision) error {
	if result.ScoreKey == "" {
		return persistence.ErrCurrentFallbackCalculationInputsChanged
	}
	if result.ScoreKey != saved.Key {
		return persistence.ErrCurrentFallbackScoreChanged
	}
	if saved.ReleaseID == nil {
		result.Layout.Decision.Reason = saved.Reason
		return nil
	}
	for _, release := range candidates.Layouts {
		if release.ID != *saved.ReleaseID {
			continue
		}
		result.StageIndex = candidates.FirstStage[release.ProviderKey]
		result.Layout.ProviderReleaseID = &release.ID
		result.Layout.Decision = MatchingLayoutSelection{Status: MatchingLayoutSelectionSelected, ReleaseID: release.ProviderKey}
		for _, assignment := range saved.Assignments {
			result.Layout.Assignments = append(result.Layout.Assignments, MatchingLayoutAssignment{
				FileMemberID: assignment.FileMemberID, ProviderTrackID: assignment.ProviderTrackID,
			})
		}
		if !slices.Equal(matchingLayoutReviewAssignments(candidates.Layouts, result.Layout), saved.Assignments) {
			return fmt.Errorf("current fallback selection positions do not match the saved decision")
		}
		return nil
	}
	return fmt.Errorf("current fallback selection outside the current universe")
}

// CurrentFallbackTerminalResult prepares the typed handoff; only the common
// result publisher may settle a terminal result or admit its apply.
func CurrentFallbackTerminalResult(input persistence.CurrentFallbackCalculationInput, scored CurrentFallbackLayout) (persistence.CurrentFallbackCalculationResult, error) {
	layout := scored.Layout
	result := persistence.CurrentFallbackCalculationResult{
		MemberIDs: []domain.MediaVariantID{},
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
		Version: matchingDecisionVersion, GroupID: input.Target.GroupID,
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
	}
	if scored.reserved {
		result.Scored = &persistence.ArtistScoreDecision{
			Key: scored.ScoreKey, Outcome: string(decision.Outcome), GroupDecision: string(core.Decision),
			Reason: core.Reason, ReleaseID: layout.ProviderReleaseID, Assignments: decision.Assignments,
		}
	}
	result.Evidence, err = json.Marshal(map[string]any{
		"automatic_score_key": scored.ScoreKey,
		"schema_version":      1, "group_decision": core.Decision, "decision_reason": core.Reason,
		"selected_release_key": layout.Decision.ReleaseID, "evaluation_decision": decision,
	})
	return result, err
}
