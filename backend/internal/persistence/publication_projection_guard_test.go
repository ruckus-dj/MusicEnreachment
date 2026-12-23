package persistence

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestPublicationProjectionArtistKeysUseOnlyReleaseAndSelectedTrack(t *testing.T) {
	t.Parallel()

	selected := catalogdb.MatchingReleaseTrack{
		ID: uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), RecordingProviderKey: "selected-recording",
		Authority: 3, FetchOrder: 5,
	}
	release := catalogdb.MatchingRelease{
		Credits: []catalogdb.MatchingReleaseCredit{{ArtistProviderKey: "relational"}},
		FieldEvidence: map[string]catalogdb.FieldEvidence{
			"artist-credit":     {Authority: 3, FetchOrder: 5},
			"__tracks":          {Authority: 3, FetchOrder: 5},
			"normalized_tracks": {Authority: 3, FetchOrder: 5},
		},
		Fields: json.RawMessage(`{
			"artist-credit":[{"artist":{"id":"RAW"}}],
			"normalized_tracks":[
				{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","medium":0,"position":0,"recording_provider_key":"selected-recording",
				 "artist-credit":[{"artist":{"id":"edition"}}],"recording":{"artist-credit":[{"artist":{"id":"embedded"}}]}},
				{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","medium":0,"position":1,"recording_provider_key":"selected-recording",
				 "artist-credit":[{"artist":{"id":"sibling-edition"}}],"recording":{"artist-credit":[{"artist":{"id":"sibling-embedded"}}]}}
			]
		}`),
	}
	entities := []MatchingProjectionEntity{{
		Kind: "recording", ProviderKey: selected.RecordingProviderKey,
		Fields: json.RawMessage(`{"artist-credit":[{"artist":{"id":"direct"}},{"artist":{"id":"RAW"}}]}`),
	}}
	want := []string{"direct", "edition", "embedded", "raw", "relational"}
	if got := publicationProjectionArtistKeys(release, selected, entities); !slices.Equal(got, want) {
		t.Errorf("selected artist dependencies = %v, want %v", got, want)
	}
}
