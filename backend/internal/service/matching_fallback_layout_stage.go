package service

import (
	"context"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func scoreFallbackReleases(ctx context.Context, captures []persistence.IncomingGroupingCapture, searchKind, query string, releases []persistence.MatchingRelease, searchScores func(string) (map[string]map[string]persistence.MatchingSearchScore, error)) ([]MatchingInput, error) {
	key := MatchingSearchKeys{Release: query}
	if searchKind == "provider_recording_search" {
		key = MatchingSearchKeys{Recording: query}
	}
	keys := make(map[uuid.UUID]MatchingSearchKeys, len(captures))
	for _, capture := range captures {
		keys[capture.VariantID] = key
	}
	var edges []MatchingInput
	for _, release := range releases {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A recording hit contributes only to editions actually named by
		// that hit, not to every edition containing that recording.
		scores, err := searchScores(release.ProviderKey)
		if err != nil {
			return nil, err
		}
		projection := persistence.ProviderMatchingSnapshot{
			Releases:     []persistence.MatchingRelease{release},
			SearchScores: scores,
		}
		pairs, err := BuildLayoutMatchingInputs(captures, projection, keys, nil)
		if err != nil {
			return nil, err
		}
		edges = append(edges, pairs...)
	}
	return edges, nil
}
