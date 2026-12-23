package persistence

import (
	"encoding/json"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// acceptedPublicationTrackNumber uses MusicBrainz's position, not our zero-based
// array offset. In a medium with a pregap, MusicBrainz numbers the pregap 0
// and the first regular track 1; the normalized collection includes both.
func acceptedPublicationTrackNumber(fields map[string]json.RawMessage, evidence map[string]catalogdb.FieldEvidence, position catalogdb.MatchingReleaseTrack) *int {
	if position.RecordingProviderKey == "" || position.Medium < 0 || position.Position < 0 {
		return nil
	}
	track := publicationNormalizedTrack(fields, evidence, position)
	if track == nil || track.MusicBrainzPosition == nil || *track.MusicBrainzPosition < 0 {
		return nil
	}
	return track.MusicBrainzPosition
}
