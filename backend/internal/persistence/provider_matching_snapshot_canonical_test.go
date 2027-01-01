package persistence

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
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

func TestFallbackReleaseProjectionEquivalence(t *testing.T) {
	base := matchingReleaseWithEmbeddedRecording()
	base.Fields = json.RawMessage(strings.Replace(string(base.Fields), `"artist-credit":[],"normalized_artist_credits":[]`,
		`"title":"Release","score":99,"artist-credit": [ {"name":"Alias"} ],"normalized_artist_credits":[{}]`, 1))
	base.Credits = []catalogdb.MatchingReleaseCredit{{Name: "untrusted"}}
	for _, mode := range []string{"direct", "discard credit", "stale tracks", "sparse", "duplicate coordinate"} {
		t.Run(mode, func(t *testing.T) {
			got := base
			got.Credits = slices.Clone(base.Credits)
			got.FieldEvidence = map[string]catalogdb.FieldEvidence{}
			for _, key := range []string{"name", "title", "score", "artist-credit", "__tracks", "media", "normalized_tracks"} {
				got.FieldEvidence[key] = catalogdb.FieldEvidence{Authority: 3, FetchOrder: 1}
			}
			switch mode {
			case "discard credit":
				delete(got.FieldEvidence, "artist-credit")
			case "stale tracks":
				got.FieldEvidence["media"] = catalogdb.FieldEvidence{Authority: 3, FetchOrder: 2}
			case "sparse":
				got.Fields = json.RawMessage(strings.Replace(string(base.Fields), `"media":[{}]`, `"media":null`, 1))
			case "duplicate coordinate":
				got.Fields = json.RawMessage(strings.Replace(string(base.Fields), `"normalized_tracks":[`, `"normalized_tracks":[{},`, 1))
			}
			// Baseline used independent decodes for the three operations.
			want := got
			want.Credits = slices.Clone(got.Credits)
			ready := canonicalMatchingReleaseComplete(want)
			if ready {
				evidence, err := json.Marshal(want.FieldEvidence)
				if err != nil {
					t.Fatal(err)
				}
				fields, usable, err := canonicalMatchingDirectFields("release", want.Name, want.Fields, evidence, want.Complete)
				if err != nil {
					t.Fatal(err)
				}
				ready = usable
				if ready {
					want.Fields = fields
					canonicalMatchingReleaseCredits(&want)
				}
			}
			usable, err := canonicalizeFallbackRelease(&got)
			if err != nil || usable != ready || usable != (mode == "direct" || mode == "discard credit") || !reflect.DeepEqual(got, want) {
				t.Fatalf("canonical release differs: usable=%t want=%t err=%v", usable, ready, err)
			}
			if mode == "direct" && got.Credits[0].Name != "Alias" || mode == "discard credit" && got.Credits[0].Name != "" {
				t.Fatalf("unexpected credit %q", got.Credits[0].Name)
			}
		})
	}
}

func TestMatchingDirectRecordingEvidence(t *testing.T) {
	id := matchingReleaseWithEmbeddedRecording().Tracks[0].RecordingProviderKey
	const fields = `"title":"Direct","length":null,"artist-credit":[],"genres":[],"relations":[],"isrcs":["A","B"]`
	stored := []byte(`{` + fields + `,"releases":[]}`)
	browse := `{"id":"` + id + `",` + fields + `}`
	lookup := strings.TrimSuffix(browse, "}") + `,"releases":[]}`
	direct := catalogdb.FieldEvidence{Authority: 3, FetchOrder: 7}
	page := direct
	page.Browse = &catalogdb.RecordingBrowseEvidence{ReleaseID: "20000000-0000-4000-8000-000000000001", Count: 1}
	proof := map[string]catalogdb.FieldEvidence{}
	for _, key := range []string{"name", "title", "length", "artist-credit", "genres", "relations", "isrcs", "releases"} {
		proof[key] = direct
	}
	check := func(name, raw string, accepted, want bool) {
		t.Helper()
		evidence, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := identityRecordingFields(id, "Direct", stored, evidence, []byte(raw), accepted); ok != want {
			t.Errorf("%s: usable=%v, want %v", name, ok, want)
		}
	}
	check("embedded", browse, false, false)
	check("search", strings.Replace(browse, "{", `{"score":100,`, 1), false, false)
	proof[DirectRecordingLookupEvidence] = direct
	check("lookup", lookup, true, true)
	check("no accepted lookup for configuration", lookup, false, false)
	check("missing releases", browse, true, false)
	check("other MBID", strings.Replace(lookup, id, page.Browse.ReleaseID, 1), true, false)
	check("mismatched value", strings.Replace(lookup, "Direct", "Other", 1), true, false)
	proof[RecordingBrowseEvidence] = page
	check("ambiguous origin", lookup, true, false)
	delete(proof, DirectRecordingLookupEvidence)
	check("browse retains earlier releases", browse, false, true)
	check("normalized ISRC order", strings.Replace(browse, `"A","B"`, `"B","A"`, 1), false, true)
	check("incomplete browse", strings.Replace(browse, `"length":null,`, "", 1), false, false)
	page.Browse.Index = 1
	check("outside page", browse, false, false)
	page.Browse.Index = 0
	delete(proof, "genres")
	check("unproven field", browse, false, false)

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
	// Equal coordinates and recording IDs in two releases do not share
	// position credits. Missing recording credits allow the embedded ones;
	// explicit null or empty credits suppress them.
	releases = append(releases, catalogdb.MatchingRelease{
		Fields: json.RawMessage(`{"normalized_tracks":[{"recording_provider_key":"` + recording + `","title":"Position","artist-credit":[{"name":"Override"}],"recording":{}}]}`),
		Tracks: []catalogdb.MatchingReleaseTrack{{RecordingProviderKey: recording}},
	})
	for _, field := range []string{"", `,"artist-credit":null`, `,"artist-credit":[]`} {
		direct := MatchingProjectionEntity{Kind: "recording", ProviderKey: recording,
			Fields: json.RawMessage(`{"title":"Direct","length":0` + field + `}`)}
		index := applyCanonicalTracks(releases, entities, map[string]MatchingProjectionEntity{recording: direct})
		first, second := releases[0].Tracks[0], releases[1].Tracks[0]
		want := []string{}
		if field == "" {
			want = []string{"Embedded artist"}
		}
		if first.TrackTitle != "Direct" || first.TrackLengthMS == nil || *first.TrackLengthMS != 0 ||
			first.TrackArtists == nil || !reflect.DeepEqual(*first.TrackArtists, want) ||
			second.TrackTitle != "Position" || second.TrackArtists == nil || !reflect.DeepEqual(*second.TrackArtists, []string{"Override"}) {
			t.Fatalf("recording field %q: first=%+v second=%+v", field, first, second)
		}
		for i := range releases {
			if !reflect.DeepEqual(index[i], matchingNormalizedTracks(releases[i].Fields)) {
				t.Fatalf("materialization received a different track index for release %d", i)
			}
		}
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
