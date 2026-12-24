package catalogdb

import (
	"encoding/json"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

type musicBrainzSlot struct {
	Medium, Position int
	RecordingKey     string `json:"recording_provider_key"`
}

type musicBrainzNumbers struct {
	media  []struct{ Position *int }
	tracks map[musicBrainzSlot]*int
}

func (n *musicBrainzNumbers) decode(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var fields struct {
		Media  []struct{ Position *int } `json:"media"`
		Tracks []struct {
			musicBrainzSlot
			Number *int `json:"musicbrainz_position"`
		} `json:"normalized_tracks"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	n.media = fields.Media
	n.tracks = make(map[musicBrainzSlot]*int, len(fields.Tracks))
	for _, t := range fields.Tracks {
		t.RecordingKey = strings.ToLower(t.RecordingKey)
		if _, exists := n.tracks[t.musicBrainzSlot]; !exists && t.RecordingKey != "" {
			n.tracks[t.musicBrainzSlot] = t.Number
		}
	}
	return nil
}

func (n musicBrainzNumbers) apply(t MatchingReleaseTrack, pos *domain.TrackPosition) {
	if t.Medium >= 0 && t.Medium < len(n.media) {
		pos.DiscNumber = n.media[t.Medium].Position
	}
	if n.tracks != nil {
		pos.Number = n.tracks[musicBrainzSlot{t.Medium, t.Position, strings.ToLower(t.RecordingProviderKey)}]
	}
}
