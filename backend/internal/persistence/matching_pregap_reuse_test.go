package persistence

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestPregapProjectionMatches(t *testing.T) {
	const releaseKey = "00000000-0000-4000-8000-000000000001"
	const hidden = "00000000-0000-4000-8000-000000000002"
	const main = "00000000-0000-4000-8000-000000000003"
	const hiddenTrack = "00000000-0000-4000-8000-000000000004"
	const mainTrack = "00000000-0000-4000-8000-000000000005"
	var raw pregapRelease
	if err := json.Unmarshal([]byte(`{"media":[{"pregap":{"id":"`+hiddenTrack+`","number":"0","recording":{"id":"`+hidden+`"}},"tracks":[{"id":"`+mainTrack+`","number":"1","recording":{"id":"`+main+`"}}]}]}`), &raw); err != nil {
		t.Fatal(err)
	}
	id := func(key string) uuid.UUID {
		return musicbrainz.ReleaseTrackID(releaseKey, key)
	}
	normalized := []ProviderNormalizedTrack{
		{ID: id(hiddenTrack), RecordingID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+hidden)), Medium: 0, Position: 0, DisplayedNumber: "0", RecordingProviderKey: hidden},
		{ID: id(mainTrack), RecordingID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+main)), Medium: 0, Position: 1, DisplayedNumber: "1", RecordingProviderKey: main},
	}
	edges := []catalogdb.MatchingReleaseTrack{
		{ID: id(hiddenTrack), Medium: 0, Position: 0, DisplayedNumber: "0", RecordingProviderKey: hidden},
		{ID: id(mainTrack), Medium: 0, Position: 1, DisplayedNumber: "1", RecordingProviderKey: main},
	}
	for _, tc := range []struct {
		name       string
		normalized []ProviderNormalizedTrack
		edges      []catalogdb.MatchingReleaseTrack
		want       bool
	}{
		{"complete", normalized, edges, true},
		{"legacy normalized", normalized[1:], edges, false},
		{"legacy edges", normalized, edges[1:], false},
		{"wrong position", normalized, []catalogdb.MatchingReleaseTrack{edges[1], edges[1]}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields, err := json.Marshal(struct {
				Tracks []ProviderNormalizedTrack `json:"normalized_tracks"`
			}{tc.normalized})
			if err != nil {
				t.Fatal(err)
			}
			if got := pregapProjectionMatches(raw, catalogdb.MatchingRelease{Fields: fields, Tracks: tc.edges}, releaseKey); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if pregapProjectionMatches(raw, catalogdb.MatchingRelease{Fields: fields, Tracks: tc.edges}, "00000000-0000-4000-8000-000000000099") {
				t.Fatal("accepted pregap projection from another release")
			}
		})
	}
}
