package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// RecalculateMatchingApply returns fresh decision evidence from the current graph.
func RecalculateMatchingApply(
	ctx context.Context,
	input persistence.CurrentArtistCalculationInput,
	header persistence.IncomingMatchEvaluationHeader,
) (json.RawMessage, error) {
	switch header.ResultKind {
	case persistence.MatchingArtistCurrentResultKind:
		if header.CurrentArtistInput == nil {
			return nil, fmt.Errorf("matching apply requires an artist witness")
		}
		input.Witness.Recovery = header.CurrentArtistInput.Recovery
		result, err := CalculateCurrentArtistResult(ctx, input)
		return result.Evidence, err
	case persistence.MatchingFallbackCurrentResultKind:
		if header.CurrentFallbackInput == nil {
			return nil, fmt.Errorf("matching apply requires a fallback witness")
		}
		return recalculateFallbackApply(ctx, input, header.CurrentFallbackInput)
	default:
		return nil, fmt.Errorf("unsupported matching apply result kind %q", header.ResultKind)
	}
}

func recalculateFallbackApply(
	ctx context.Context,
	input persistence.CurrentArtistCalculationInput,
	witness *persistence.CurrentFallbackInputV1,
) (json.RawMessage, error) {
	releases := make(map[string]catalogdb.MatchingRelease, len(input.Projection.Releases))
	for _, release := range input.Projection.Releases {
		releases[release.ProviderKey] = release
	}

	fallback := persistence.CurrentFallbackCalculationInput{
		Target:     input,
		Exhausted:  true,
		PlanSHA256: witness.PlanSHA256,
		Stages:     make([]persistence.CurrentFallbackStageInput, len(witness.ScoredStages)),
	}
	for i, scored := range witness.ScoredStages {
		stage := &fallback.Stages[i]
		stage.Index = scored.StageIndex
		stage.Witness = scored
		stage.Fact.Result.ReleaseIDs = scored.RankedReleaseIDs
		stage.Projection.Source = input.Projection.Source
		stage.Projection.ProjectionEntities = input.Projection.ProjectionEntities
		stage.Projection.Releases = make([]catalogdb.MatchingRelease, 0, len(scored.RankedReleaseIDs))
		for _, id := range scored.RankedReleaseIDs {
			release, ok := releases[id]
			if !ok {
				return nil, fmt.Errorf("missing fallback release %q in current graph", id)
			}
			stage.Projection.Releases = append(stage.Projection.Releases, release)
		}
	}

	layout, err := CalculateCurrentFallbackLayout(ctx, fallback)
	if err != nil {
		return nil, err
	}
	result, err := CurrentFallbackTerminalResult(fallback, layout)
	return result.Evidence, err
}
