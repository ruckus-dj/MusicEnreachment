package persistence

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func matchingReleaseWithEmbeddedRecording() catalogdb.MatchingRelease {
	recording := "10000000-0000-4000-8000-000000000001"
	return catalogdb.MatchingRelease{
		Name:     "Release",
		Complete: true,
		Fields:   json.RawMessage(`{"artist-credit":[],"normalized_artist_credits":[],"media":[{}],"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recording + `","recording":{"title":"Embedded"}}]}`),
		Tracks:   []catalogdb.MatchingReleaseTrack{{RecordingProviderKey: recording, RecordingTitle: "Embedded"}},
	}
}

func TestCanonicalMatchingReleaseComplete(t *testing.T) {
	release := matchingReleaseWithEmbeddedRecording()
	recording := release.Tracks[0].RecordingProviderKey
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

func TestMatchingDirectRecordingEvidence(t *testing.T) {
	fresh := ProviderSourceEntity{Kind: "recording", FieldEvidence: map[string]catalogdb.FieldEvidence{
		DirectRecordingLookupEvidence: {Authority: 3},
	}}
	if _, err := providerEvidenceForMerge([]byte(`{"title":{"authority":"3"}}`), fresh, 8); err == nil {
		t.Fatal("invalid field evidence must still block the merge")
	}
	for _, tc := range []struct {
		name, marker  string
		stored, fresh bool
	}{
		{"null", `null`, false, false},
		{"empty object", `{}`, false, false},
		{"string authority", `{"authority":"3","fetch_order":7}`, false, false},
		{"wrong authority", `{"authority":2,"fetch_order":7}`, false, false},
		{"zero order", `{"authority":3,"fetch_order":0}`, false, true},
		{"valid", `{"authority":3,"fetch_order":7}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := matchingReleaseWithEmbeddedRecording()
			entity := MatchingProjectionEntity{
				Kind:        "recording",
				ProviderKey: release.Tracks[0].RecordingProviderKey,
				Name:        "Direct",
				Authority:   3,
				Fields:      json.RawMessage(`{"title":"Direct"}`),
				FieldEvidence: json.RawMessage(`{"name":{"authority":3,"fetch_order":7},
					"title":{"authority":3,"fetch_order":7},"__direct_recording_lookup":` + tc.marker + `}`),
			}
			snapshot := ProviderMatchingSnapshot{
				Releases:           []catalogdb.MatchingRelease{release},
				ProjectionEntities: []MatchingProjectionEntity{entity},
			}
			if got := snapshot.HasMatchingCards(); got != tc.stored {
				t.Errorf("HasMatchingCards() = %v, want %v", got, tc.stored)
			}
			_, usable, err := canonicalMatchingDirectFields(entity.Kind, entity.Name, entity.Fields, entity.FieldEvidence, entity.Complete)
			if err != nil || usable != tc.stored {
				t.Errorf("canonical usable = %v, want %v, err = %v", usable, tc.stored, err)
			}
			merged, err := providerEvidenceForMerge(entity.FieldEvidence, fresh, 8)
			if err != nil || merged[DirectRecordingLookupEvidence] != (catalogdb.FieldEvidence{Authority: 3, FetchOrder: 8}) ||
				merged["title"] != (catalogdb.FieldEvidence{Authority: 3, FetchOrder: 7}) {
				t.Fatalf("fresh proof did not preserve field evidence: %+v, %v", merged, err)
			}
			err = ProjectRecoveryTracks(&snapshot)
			if !tc.fresh {
				if !errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
					t.Errorf("fresh recovery error = %v, want unavailable recording", err)
				}
				return
			}
			if title := snapshot.Releases[0].Tracks[0].RecordingTitle; err != nil || title != entity.Name {
				t.Errorf("fresh recovery title = %q, err = %v", title, err)
			}
		})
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
	alias := "10000000-0000-4000-8000-000000000002"
	embedded := "10000000-0000-4000-8000-000000000003"
	fields := json.RawMessage(`{"artist-credit":[{"name":"Override","artist":{"id":"ignored","name":"Embedded"}},
		{"artist":{"id":"` + id + `"}},{"name":"Alias","artist":{"id":"` + alias + `"}},
		{"artist":{"id":"` + embedded + `","name":"Embedded only"}}]}`)
	if got := canonicalMatchingRecordingArtistKeys(fields); !reflect.DeepEqual(got, []string{id, alias, embedded}) {
		t.Fatalf("artist dependencies = %v", got)
	}
	names := map[string]string{id: "Canonical", alias: "Original", embedded: "Display", "ignored": "Other"}
	object, _ := matchingRawObject(fields)
	credits := matchingScoringCredits(object["artist-credit"], names)
	if len(credits) != 4 || credits[0].EmbeddedName != "Embedded" || credits[3].EmbeddedName != "Embedded only" ||
		credits[2].DisplayName() != "Alias" || credits[2].EmbeddedName != "Original" {
		t.Fatalf("scoring credits = %+v", credits)
	}
	got, present := matchingRecordingArtistNames(fields, names)
	if !present || !reflect.DeepEqual(got, []string{"Override", "Canonical", "Alias", "Display"}) {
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
