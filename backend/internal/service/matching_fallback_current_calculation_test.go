package service

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func TestCurrentFallbackSearchScoresStayWithinSelectedEdition(t *testing.T) {
	t.Parallel()
	result := persistence.MatchingFallbackUniverse{
		Kind: "provider_recording_search",
		Hits: []persistence.MatchingFallbackUniverseHit{
			{ID: "recording-a", Score: new(0.0), ReleaseIDs: []string{"release-a"}},
			{ID: "recording-b", ReleaseIDs: []string{"release-a"}},
			{ID: "recording-other", Score: new(77.0), ReleaseIDs: []string{"release-other"}},
		},
	}
	scores := currentFallbackSearchScores(result, "release-a")
	if got, ok := scores["recording-a"]; !ok || !got.Present || got.Value != 0 {
		t.Fatalf("explicit zero score = %+v, present=%v", got, ok)
	}
	if got, ok := scores["recording-b"]; !ok || got.Present || got.Value != 0 {
		t.Fatalf("missing score = %+v, present=%v", got, ok)
	}
	if len(scores) != 2 {
		t.Fatalf("unexpected off-edition scores: %+v", scores)
	}
	result.Kind = "provider_release_search"
	result.Hits = []persistence.MatchingFallbackUniverseHit{
		{ID: "release-a", Score: new(77.0)},
		{ID: "release-other", Score: new(42.0)},
	}
	scores = currentFallbackSearchScores(result, "release-a")
	if got := scores["release-a"]; len(scores) != 1 || !got.Present || got.Value != 77 {
		t.Fatalf("unexpected release scores: %+v", scores)
	}
	result.Kind = "provider_release_lookup"
	result.Hits = []persistence.MatchingFallbackUniverseHit{{ID: "release-a"}}
	if scores := currentFallbackSearchScores(result, "release-a"); len(scores) != 0 {
		t.Fatalf("direct release lookup produced search scores: %+v", scores)
	}
}

func TestCurrentFallbackOnlyFullEditionStopsBeforeExhaustion(t *testing.T) {
	t.Parallel()
	capture := matchingLayoutIncomingCapture(uuid.New(), uuid.New(), 1)
	capture.Tags = json.RawMessage(`{"ALBUM":["Album"],"TITLE":["Track 1"],"TRACKNUMBER":["1"]}`)
	partial := matchingLayoutIncomingRelease("partial", 2, `{}`)
	full := matchingLayoutIncomingRelease("full", 1, `{}`)
	makeStage := func(index int, kind string, releases ...persistence.MatchingRelease) persistence.CurrentFallbackStageInput {
		providerKind, _, _ := policy.ProviderKindForFallbackStage(kind)
		stage := persistence.CurrentFallbackStageInput{
			Index: index,
			Fact: persistence.MatchingFallbackStageFact{
				Stage:  policy.TypedFallbackQueryStage{Kind: kind, Query: kind + ":query", Limit: 10},
				Result: persistence.MatchingFallbackUniverse{Kind: providerKind},
			},
		}
		for _, release := range releases {
			stage.Shortlist = append(stage.Shortlist, release.ProviderKey)
			stage.Projection.Releases = append(stage.Projection.Releases, release)
		}
		return stage
	}
	first := makeStage(0, "album", partial)
	input := persistence.CurrentFallbackCalculationInput{
		Target: persistence.CurrentArtistCalculationInput{PairThreshold: .7, ScoringCaptures: []persistence.IncomingGroupingCapture{capture}},
		Stages: []persistence.CurrentFallbackStageInput{first},
	}
	result, err := CalculateCurrentFallbackLayout(t.Context(), input)
	if err != nil || result.Layout.Decision.Status != MatchingLayoutSelectionNone {
		t.Fatalf("partial stopped retrieval: %+v, %v", result.Layout.Decision, err)
	}
	input.Stages = []persistence.CurrentFallbackStageInput{makeStage(1, "isrc", full)}
	result, err = CalculateCurrentFallbackLayout(t.Context(), input)
	if err != nil || !result.Layout.Decision.FullEdition || result.StageIndex != 1 || result.Layout.Decision.ReleaseID != full.ProviderKey {
		t.Fatalf("full edition did not stop retrieval: %+v, %v", result.Layout.Decision, err)
	}
	input.Exhausted = true
	input.Stages = []persistence.CurrentFallbackStageInput{first, makeStage(1, "isrc"), makeStage(2, "track")}
	result, err = CalculateCurrentFallbackLayout(t.Context(), input)
	if err != nil || result.Layout.Decision.Status != MatchingLayoutSelectionSelected || result.Layout.Decision.FullEdition ||
		result.StageIndex != 0 || result.Layout.Decision.ReleaseID != partial.ProviderKey {
		t.Fatalf("exhausted retrieval lost qualifying second-pass layout: %+v, %v", result.Layout.Decision, err)
	}
	input.Stages[2] = makeStage(2, "track", full)
	result, err = CalculateCurrentFallbackLayout(t.Context(), input)
	if err != nil || !result.Layout.Decision.FullEdition || result.StageIndex != 2 || result.Layout.Decision.ReleaseID != full.ProviderKey {
		t.Fatalf("partial superseded later full edition: %+v, %v", result.Layout.Decision, err)
	}
}
