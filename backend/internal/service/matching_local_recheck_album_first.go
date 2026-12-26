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

	stage, err := CalculateMatchingLayoutStage(ctx, input.Captures, input.MusicBrainz, input.MusicBrainzAcoustIDScores, input.Threshold)
	tied := reviewTies && stage.Decision.tied
	if err != nil {
		return MatchingLayoutRecheck{}, err
	}
	result := MatchingLayoutRecheck{Status: MatchingLayoutRecheckIneligible, MusicBrainz: stage}
	if stage.Decision.Status != MatchingLayoutSelectionSelected {
		result.Reason = stage.Decision.Reason
		return result, nil
	}
	if len(stage.Assignments) != len(localPairs) {
		result.Status = MatchingLayoutRecheckRetained
		result.Reason = "MusicBrainz does not cover the current Local sources"
		return result, nil
	}
	if tied {
		result.Status = MatchingLayoutRecheckRetained
		result.Reason = "equally scored MusicBrainz recovery editions need manual review"
		return result, nil
	}
	if input.Published {
		result.Status = MatchingLayoutRecheckMusicBrainz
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
	if matchingLayoutRecheckStrictlyBetter(stage.Decision.exactScore, localScore) {
		result.Status = MatchingLayoutRecheckMusicBrainz
		return result, nil
	}
	result.Reason = "MusicBrainz is not strictly better than the current Local layout"
	return result, nil
}
