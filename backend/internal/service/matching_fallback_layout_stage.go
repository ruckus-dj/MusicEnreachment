package service

import (
	"context"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// Fallback searches discover release identities but their scores do not
// contribute to either automatic selection or reconstructed review scores.
func scoreFallbackReleases(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	releases []catalogdb.MatchingRelease,
) ([]MatchingInput, error) {
	var edges []MatchingInput
	for _, release := range releases {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		projection := persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}}
		pairs, err := BuildLayoutMatchingInputs(captures, projection, nil, nil)
		if err != nil {
			return nil, err
		}
		edges = append(edges, pairs...)
	}
	return edges, nil
}
