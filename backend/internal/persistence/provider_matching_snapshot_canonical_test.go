package persistence

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestCanonicalMatchingReleaseComplete(t *testing.T) {
	recording := "10000000-0000-4000-8000-000000000001"
	release := catalogdb.MatchingRelease{
		Name:   "Release",
		Fields: json.RawMessage(`{"artist-credit":[],"normalized_artist_credits":[],"media":[{}],"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recording + `","recording":{"title":"Embedded"}}]}`),
		Tracks: []catalogdb.MatchingReleaseTrack{{RecordingProviderKey: recording}},
	}
	if !canonicalMatchingReleaseComplete(release) {
		t.Fatal("complete graph rejected")
	}
	for _, fields := range []string{
		`{"artist-credit":[],"normalized_artist_credits":[],"media":null,"normalized_tracks":[]}`,
		`{"artist-credit":[],"normalized_artist_credits":[],"media":[],"normalized_tracks":[{"recording_provider_key":"` + recording + `","recording":null}]}`,
	} {
		sparse := release
		sparse.Fields = json.RawMessage(fields)
		if canonicalMatchingReleaseComplete(sparse) {
			t.Fatalf("sparse graph accepted: %s", fields)
		}
	}
}

func TestCanonicalMatchingTrackEmbeddedCreditDoesNotUseGlobalArtist(t *testing.T) {
	artist := "10000000-0000-4000-8000-000000000001"
	recording := "10000000-0000-4000-8000-000000000002"
	releases := []catalogdb.MatchingRelease{{
		Fields: json.RawMessage(`{"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recording + `","recording":{"title":"Embedded","artist-credit":[{"artist":{"id":"` + artist + `","name":"Embedded artist"}}]}}]}`),
		Tracks: []catalogdb.MatchingReleaseTrack{{RecordingProviderKey: recording}},
	}}
	entities := []MatchingProjectionEntity{{Kind: "artist", ProviderKey: artist, Name: "Unrelated global name"}}
	applyCanonicalMatchingTrackProjections(releases, entities)
	track := releases[0].Tracks[0]
	if len(track.ScoringCredits) != 1 || track.ScoringCredits[0].DisplayName() != "Embedded artist" || track.TrackTitle != "Embedded" || track.TrackArtists == nil || !reflect.DeepEqual(*track.TrackArtists, []string{"Embedded artist"}) {
		t.Fatalf("unexpected embedded projection: %+v", track)
	}
}

func TestCanonicalMatchingRecordingArtistKeys(t *testing.T) {
	id := "10000000-0000-4000-8000-000000000001"
	fields := json.RawMessage(`{"artist-credit":[{"name":"Override","artist":{"id":"ignored"}},{"artist":{"id":"` + id + `"}}]}`)
	if got := canonicalMatchingRecordingArtistKeys(fields); !reflect.DeepEqual(got, []string{id}) {
		t.Fatalf("artist dependencies = %v", got)
	}
	names := map[string]string{id: "Canonical", "ignored": "Other"}
	got, present := matchingRecordingArtistNames(fields, names)
	if !present || !reflect.DeepEqual(got, []string{"Override", "Canonical"}) {
		t.Fatalf("recording artists = %v, present=%t", got, present)
	}
	for _, raw := range []string{`null`, `[]`, `[{"artist":{"id":"unknown"}}]`, `{}`} {
		if got, present := matchingArtistCreditNames(json.RawMessage(raw), names); !present || got == nil || len(got) != 0 {
			t.Fatalf("credit %s should suppress fallback, got %v, present=%t", raw, got, present)
		}
	}
	if got, present := matchingArtistCreditNames(nil, names); present || got != nil {
		t.Fatalf("missing credit = %v, present=%t", got, present)
	}
}
