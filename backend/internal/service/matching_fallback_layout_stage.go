package service

import (
	"context"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// Fallback searches discover release identities but their scores do not
// contribute to either automatic selection or reconstructed review scores.
func scoreFallbackReleases(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	releases []persistence.MatchingRelease,
) ([]MatchingInput, error) {
	var edges []MatchingInput
	for _, release := range releases {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		projection := persistence.ProviderMatchingSnapshot{Releases: []persistence.MatchingRelease{release}}
		pairs, err := BuildLayoutMatchingInputs(captures, projection, nil, nil)
		if err != nil {
			return nil, err
		}
		edges = append(edges, pairs...)
	}
	return edges, nil
}
