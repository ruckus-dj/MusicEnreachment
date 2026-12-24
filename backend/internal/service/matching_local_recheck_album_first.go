package service

import (
	"context"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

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
