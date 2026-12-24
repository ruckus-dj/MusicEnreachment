package catalog

import (
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
)

// TrialIDs selects from a complete, offline MusicBrainz catalog. A hit on a
// recording includes every edition containing it, regardless of text rank.
type TrialIDs struct {
	recordings, releases map[string]bool
}

func (ids *TrialIDs) Add(recordings, releases []domain.ExternalID) error {
	if ids.recordings == nil {
		ids.recordings, ids.releases = make(map[string]bool), make(map[string]bool)
	}
	for _, pair := range []struct {
		values []domain.ExternalID
		set    map[string]bool
	}{{recordings, ids.recordings}, {releases, ids.releases}} {
		for _, value := range pair.values {
			if value.Namespace != "musicbrainz" {
				continue
			}
			if !ValidMBID(value.ID) {
				return ErrIncomplete
			}
			pair.set[strings.ToLower(value.ID)] = true
		}
	}
	return nil
}

func (ids TrialIDs) Includes(card matching.TrialRelease) bool {
	if ids.releases[strings.ToLower(card.ID)] {
		return true
	}
	for _, pos := range card.Positions {
		if ids.recordings[strings.ToLower(pos.RecordingMBID)] {
			return true
		}
	}
	return false
}
