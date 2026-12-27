package service

import "context"

func recheckLocalGlobal(
	ctx context.Context,
	input MatchingLayoutRecheckInput,
) (MatchingLayoutRecheck, error) {
	if input.AuthorityMode != "automatic" {
		return ineligibleMatchingLayoutRecheck("manual matching authority is never overridden"), nil
	}
	view, _, err := matchingLayoutStageFiles(input.Captures)
	if err != nil {
		return MatchingLayoutRecheck{}, err
	}
	reason := matchingLayoutRecheckLocalPairs(view.Files, input.CurrentLocal, input.CurrentLocalAssignments)
	if reason != "" {
		return ineligibleMatchingLayoutRecheck(reason), nil
	}

	stage, err := CalculateMatchingLayoutStage(ctx, input.Captures, input.MusicBrainz, input.MusicBrainzAcoustIDScores, input.Threshold)
	if err != nil {
		return MatchingLayoutRecheck{}, err
	}
	result := MatchingLayoutRecheck{Status: MatchingLayoutRecheckIneligible, MusicBrainz: stage}
	if stage.Decision.Status != MatchingLayoutSelectionSelected {
		result.Reason = stage.Decision.Reason
		return result, nil
	}
	result.Status = MatchingLayoutRecheckMusicBrainz
	return result, nil
}
