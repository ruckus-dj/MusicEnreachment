package service

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// ScorePublicationMatchingCapture scores only the accepted pair. A retained
// source can outlive its work and fingerprint, so use the frozen observation.
func ScorePublicationMatchingCapture(capture persistence.IncomingGroupingCapture, provider persistence.PublicationProviderTagContext) (*float64, error) {
	position := provider.Position
	if capture.MediaVariantID == nil || !capture.VariantID.Equal(capture.MediaVariantID) ||
		provider.Release.ProviderKey == "" || position.ID == uuid.Nil || position.RecordingProviderKey == "" {
		return nil, nil
	}
	var selected []catalogdb.MatchingReleaseTrack
	for _, track := range provider.Release.Tracks {
		if track.Medium == position.Medium && track.Position == position.Position {
			if track.ID != position.ID || track.RecordingProviderKey != position.RecordingProviderKey {
				return nil, nil
			}
			selected = append(selected, track)
		}
	}
	if len(selected) == 0 {
		return nil, nil
	}
	if len(selected) != 1 {
		return nil, fmt.Errorf("publication matching pair is ambiguous")
	}
	captures := []persistence.IncomingGroupingCapture{capture}
	view, err := incomingFilesFromCaptures(captures)
	if err != nil {
		return nil, err
	}
	sources, err := matchingSources(view.Files, captures, true)
	if err != nil || len(sources) != 1 {
		return nil, err
	}
	row := provider.Release
	row.Tracks = selected
	reader := catalogdb.SnapshotReader{ProviderCode: "musicbrainz"}
	releases, err := reader.LoadReleases(provider.Source.ProviderID, []catalogdb.MatchingRelease{row}, domain.ReleaseMatching())
	if err != nil {
		return nil, err
	}
	card, err := matchingEdition(releases[0], row, nil, nil)
	if err != nil {
		return nil, err
	}
	track := card.Positions[0].Track
	if selected[0].Local == nil || selected[0].Local.MusicBrainz {
		if value, ok := capture.AcoustIDScores[strings.ToLower(position.RecordingProviderKey)]; ok {
			track.AcoustID = &value
		}
	}
	score, err := matching.ScoreTrack(sources[0].File, track, nil)
	if err != nil || score.Weight == 0 {
		return nil, err
	}
	return &score.Value, nil
}

func ScorePublicationMatchingLayoutCapture(capture persistence.IncomingGroupingCapture, provider persistence.PublicationProviderTagContext) (*float64, bool, error) {
	score, err := ScorePublicationMatchingCapture(capture, provider)
	return score, score != nil, err
}
