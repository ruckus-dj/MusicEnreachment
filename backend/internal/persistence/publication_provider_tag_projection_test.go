package persistence

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func BuildPublicationProviderCanonicalTagPatch(context PublicationProviderTagContext) (map[string][]string, error) {
	return buildPublicationProviderCanonicalTagPatch(context, nil)
}

func TestBuildPublicationProviderCanonicalTagPatchUsesAcceptedFieldsAndTrackOverride(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Name = "stale source-name fallback"
	context.Release.Fields = json.RawMessage(`{"title":"Accepted album","disambiguation":"edition","normalized_tracks":[{"medium":1,"position":2,"recording_provider_key":"recording-key","title":"Track override"}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"title": {}, "disambiguation": {}, "normalized_tracks": {}}
	context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey = 1, 2, "recording-key"
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Name: "stale source recording title", Fields: json.RawMessage(`{"title":"Recording title"}`), FieldEvidence: json.RawMessage(`{"title":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"ALBUM": {"Accepted album (edition)"}, "TITLE": {"Track override"}}
	if !reflect.DeepEqual(patch, want) {
		t.Fatalf("patch = %#v, want %#v", patch, want)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchUsesRecordingFieldsNotNameFallback(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Name = "unproven release name"
	context.Release.Fields = json.RawMessage(`{}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{}
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Name: "unproven recording name", Fields: json.RawMessage(`{"title":"Proven recording title"}`), FieldEvidence: json.RawMessage(`{"title":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(patch, map[string][]string{"TITLE": {"Proven recording title"}}) {
		t.Fatalf("patch = %#v", patch)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchUsesPositionEmbeddedRecordingBeforeUnmarkedProjection(t *testing.T) {
	const recordingKey = "33333333-3333-4333-8333-333333333333"
	const artistKey = "44444444-4444-4444-8444-444444444444"
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recordingKey + `","recording":{"title":"Position embedded title","artist-credit":[{"name":"Position credit","artist":{"id":"` + artistKey + `"}}]}}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"normalized_tracks": {}}
	context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey = 0, 0, recordingKey
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{
		Kind: "recording", ProviderKey: recordingKey,
		Fields:        json.RawMessage(`{"title":"Unmarked shared title","artist-credit":[{"name":"Unmarked shared credit","artist":{"id":"` + artistKey + `"}}],"isrcs":["USAAA0000001"]}`),
		FieldEvidence: json.RawMessage(`{"title":{},"artist-credit":{},"isrcs":{}}`),
	}

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(patch["TITLE"], []string{"Position embedded title"}) {
		t.Fatalf("title = %#v, want position-embedded title", patch["TITLE"])
	}
	if !reflect.DeepEqual(patch["ARTIST"], []string{"Position credit"}) || !reflect.DeepEqual(patch["ARTISTS"], []string{"Position credit"}) {
		t.Fatalf("credits = %#v/%#v, want position-embedded credit", patch["ARTIST"], patch["ARTISTS"])
	}
	if _, exists := patch["ISRC"]; exists {
		t.Fatalf("unmarked recording projection leaked ISRC: %#v", patch["ISRC"])
	}
}

func TestBuildPublicationProviderCanonicalTagPatchUsesDirectRecordingMarkerBeforeEmbeddedRecording(t *testing.T) {
	const recordingKey = "33333333-3333-4333-8333-333333333333"
	const artistKey = "44444444-4444-4444-8444-444444444444"
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recordingKey + `","recording":{"title":"Position embedded title","artist-credit":[{"name":"Position credit","artist":{"id":"` + artistKey + `"}}]}}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"normalized_tracks": {}}
	context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey = 0, 0, recordingKey
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{
		Kind: "recording", ProviderKey: recordingKey,
		Fields:        json.RawMessage(`{"title":"Direct recording title","artist-credit":[{"name":"Direct credit","artist":{"id":"` + artistKey + `"}}]}`),
		FieldEvidence: json.RawMessage(`{"title":{},"artist-credit":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`),
	}

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(patch["TITLE"], []string{"Direct recording title"}) {
		t.Fatalf("title = %#v, want direct recording title", patch["TITLE"])
	}
	if !reflect.DeepEqual(patch["ARTIST"], []string{"Direct credit"}) || !reflect.DeepEqual(patch["ARTISTS"], []string{"Direct credit"}) {
		t.Fatalf("credits = %#v/%#v, want direct recording credit", patch["ARTIST"], patch["ARTISTS"])
	}
}

func TestCurrentRepublishProjectionKeepsNestedArtistNamesAndCreditsSeparate(t *testing.T) {
	const recordingKey = "33333333-3333-4333-8333-333333333333"
	const artistKey = "44444444-4444-4444-8444-444444444444"
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"artist-credit":[{"name":"Album alias","joinphrase":" & ","artist":{"id":"` + artistKey + `","name":"Nested Artist"}}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"artist-credit": {}}
	context.Position.RecordingProviderKey = recordingKey
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{
		Kind: "recording", ProviderKey: recordingKey,
		Fields:        json.RawMessage(`{"artist-credit":[{"name":"Track alias","joinphrase":" feat. ","artist":{"id":"` + artistKey + `","name":"Nested Artist"}}]}`),
		FieldEvidence: json.RawMessage(`{"artist-credit":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`),
	}
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string][]string{
		"ARTISTS": {"Nested Artist"}, "ALBUMARTISTS": {"Nested Artist"},
		"ARTIST": {"Track alias feat. "}, "ALBUMARTIST": {"Album alias & "},
	} {
		if !reflect.DeepEqual(patch[key], want) {
			t.Errorf("%s = %q, want %q", key, patch[key], want)
		}
	}
}

func TestCurrentRepublishFallsBackToArtistNameForMissingCreditLabel(t *testing.T) {
	const artist = "44444444-4444-4444-8444-444444444444"
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"artist-credit":[{"artist":{"id":"` + artist + `","name":"Nested Artist"}}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"artist-credit": {}}
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil || !reflect.DeepEqual(patch["ALBUMARTIST"], []string{"Nested Artist"}) {
		t.Fatalf("album credit patch = %v, err=%v", patch, err)
	}
}

func TestCurrentRepublishCreditReplacementRequiresCompleteResolvableList(t *testing.T) {
	const artist = "44444444-4444-4444-8444-444444444444"
	const recording = "33333333-3333-4333-8333-333333333333"
	for _, test := range []struct {
		name     string
		value    string
		evidence bool
		clears   bool
	}{
		{name: "absent", value: `{}`},
		{name: "explicit empty", value: `{"artist-credit":[]}`, evidence: true, clears: true},
		{name: "unresolved name", value: `{"artist-credit":[{"artist":{"id":"` + artist + `"}}]}`, evidence: true},
		{name: "unresolved identity", value: `{"artist-credit":[{"name":"Alias"}]}`, evidence: true},
		{name: "invalid identity", value: `{"artist-credit":[{"name":"Alias","artist":{"id":"not-a-mbid"}}]}`, evidence: true},
		{name: "partial missing name", value: `{"artist-credit":[{"name":"Good","artist":{"id":"` + artist + `"}},{"artist":{"id":"55555555-5555-4555-8555-555555555555"}}]}`, evidence: true},
		{name: "partial missing identity", value: `{"artist-credit":[{"name":"Good","artist":{"id":"` + artist + `"}},{"name":"No identity"}]}`, evidence: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			context := publicationTagProjectionFixture()
			context.Release.Fields = json.RawMessage(test.value)
			context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{}
			if test.evidence {
				context.Release.FieldEvidence["artist-credit"] = catalogdb.FieldEvidence{}
			}
			context.Position.RecordingProviderKey = recording
			context.RecordingBound = true
			context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: recording, Fields: json.RawMessage(test.value),
				FieldEvidence: json.RawMessage(`{"artist-credit":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}
			patch, err := BuildPublicationProviderCanonicalTagPatch(context)
			if err != nil {
				t.Fatal(err)
			}
			current := map[string][]string{"ARTIST": {"Current"}, "ARTISTS": {"Current Artist"},
				"ALBUMARTIST": {"Current album"}, "ALBUMARTISTS": {"Current Album Artist"}}
			updated, err := publication.ApplyProviderTagPatch(current, patch, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"ARTIST", "ARTISTS", "ALBUMARTIST", "ALBUMARTISTS"} {
				got, exists := patch[key]
				if exists != test.clears || (exists && len(got) != 0) {
					t.Errorf("%s = %v, present=%v; want clear=%v", key, got, exists, test.clears)
				}
				if test.clears && len(updated[key]) != 0 || !test.clears && !reflect.DeepEqual(updated[key], current[key]) {
					t.Errorf("CURRENT %s = %v after patch", key, updated[key])
				}
			}
		})
	}
}

func TestCurrentRepublishPositionCreditDoesNotReplaceWithPartialEvidence(t *testing.T) {
	const recording = "33333333-3333-4333-8333-333333333333"
	const artist = "44444444-4444-4444-8444-444444444444"
	for _, test := range []struct {
		name     string
		position string
		direct   bool
	}{
		{name: "track credit blocks recording fallback", position: `"artist-credit":[{"name":"Unresolved"}]`, direct: true},
		{name: "embedded recording credit", position: `"recording":{"artist-credit":[{"name":"Good","artist":{"id":"` + artist + `"}},{"name":"Unresolved"}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			context := publicationTagProjectionFixture()
			context.Release.Fields = json.RawMessage(`{"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recording + `",` + test.position + `}]}`)
			context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"normalized_tracks": {}}
			context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey = 0, 0, recording
			context.RecordingBound = true
			if test.direct {
				context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: recording,
					Fields:        json.RawMessage(`{"artist-credit":[{"name":"Fallback","artist":{"id":"` + artist + `"}}]}`),
					FieldEvidence: json.RawMessage(`{"artist-credit":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}
			}
			patch, err := BuildPublicationProviderCanonicalTagPatch(context)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"ARTIST", "ARTISTS", "MUSICBRAINZ_ARTISTID"} {
				if value, present := patch[key]; present {
					t.Errorf("incomplete position evidence produced %s=%v", key, value)
				}
			}
		})
	}
}

func TestBuildPublicationProviderCanonicalTagPatchDerivesBoundRecordingMBIDWithoutProjection(t *testing.T) {
	const recordingKey = "33333333-3333-4333-8333-333333333333"
	context := publicationTagProjectionFixture()
	context.Position.RecordingProviderKey = recordingKey
	context.RecordingBound = true

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(patch, map[string][]string{"MUSICBRAINZ_TRACKID": {recordingKey}}) {
		t.Fatalf("patch = %#v, want bound recording MBID without projection", patch)
	}

	context.RecordingBound = false
	patch, err = BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("unbound recording patch = %#v, want none", patch)
	}

	intent := RecordingIdentityIntent{
		ReleaseID: uuid.New(), RecordingID: uuid.New(), Provider: "musicbrainz",
		CurrentID: uuid.MustParse(recordingKey), TargetID: uuid.New(),
	}
	for _, tc := range []struct {
		provider             string
		id                   uuid.UUID
		before, after, valid bool
	}{
		{"musicbrainz", intent.CurrentID, true, false, true},
		{"musicbrainz", intent.CurrentID, true, true, false},
		{"musicbrainz", intent.TargetID, false, true, true},
		{"musicbrainz", intent.TargetID, true, true, false},
		{"musicbrainz", uuid.New(), false, false, true},
		{"musicbrainz", uuid.New(), false, true, false},
		{"local", uuid.New(), true, true, true},
		{"local", uuid.New(), false, true, false},
	} {
		key := &RecordingIdentityKey{tc.provider, uuid.New(), uuid.New()}
		p := RecordingIdentityPosition{
			RecordingID: intent.RecordingID, Effective: key, Pin: key,
			ProviderRecording:    &RecordingIdentityRecording{tc.provider, tc.id, "Pair"},
			RecordingBoundBefore: tc.before, RecordingBoundAfter: tc.after,
		}
		if p.validBounds(intent) != tc.valid {
			t.Errorf("unexpected binding authority for %+v", tc)
		}
		p.Effective = nil
		if p.validBounds(intent) {
			t.Errorf("provider recording without effective pair: %+v", tc)
		}
	}
	p := RecordingIdentityPosition{RecordingBoundAfter: true}
	if p.validBounds(intent) {
		t.Fatal("missing provider recording acquired authority")
	}
}

func TestBuildPublicationProviderCanonicalTagPatchProjectsAcceptedReleaseAndRecordingFields(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.ProviderKey = "11111111-1111-4111-8111-111111111111"
	context.Release.Fields = json.RawMessage(`{"date":"1999-02-03","release-group":{"id":"22222222-2222-4222-8222-222222222222","first-release-date":"1998","primary-type":"Album","secondary-types":["Compilation","Live"]}}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"date": {}, "release-group": {}}
	context.Position.RecordingProviderKey = "33333333-3333-4333-8333-333333333333"
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{
		Kind: "recording", ProviderKey: context.Position.RecordingProviderKey,
		Fields:        json.RawMessage(`{"isrcs":["USAAA9900001","USAAA9900002"]}`),
		FieldEvidence: json.RawMessage(`{"isrcs":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`),
	}

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"RELEASEDATE":                {"1999-02-03"},
		"MUSICBRAINZ_ALBUMID":        {"11111111-1111-4111-8111-111111111111"},
		"MUSICBRAINZ_RELEASEGROUPID": {"22222222-2222-4222-8222-222222222222"},
		"ORIGINALDATE":               {"1998"},
		"RELEASETYPE":                {"Album"},
		"RELEASETYPES":               {"Compilation", "Live"},
		"MUSICBRAINZ_TRACKID":        {"33333333-3333-4333-8333-333333333333"},
		"ISRC":                       {"USAAA9900001", "USAAA9900002"},
	}
	if !reflect.DeepEqual(patch, want) {
		t.Fatalf("patch = %#v, want %#v", patch, want)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchProjectsOrderedAcceptedLabelCatalogAndGenres(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"label-info":[{"label":{"name":"Label B"},"catalog-number":"CAT-2"},{"catalog-number":"CAT-1"},{"label":{"name":"Label B"},"catalog-number":"CAT-2"}],"genres":[{"id":"00000000-0000-4000-8000-000000000001","name":"Genre B","count":1},{"id":"00000000-0000-4000-8000-000000000002","name":"Genre A","count":99},{"id":"00000000-0000-4000-8000-000000000001","name":"Genre B","count":2}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"label-info": {}, "genres": {}}
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"LABEL":         {"Label B", "Label B"},
		"CATALOGNUMBER": {"CAT-2", "CAT-1", "CAT-2"},
		"GENRE":         {"Genre B", "Genre A"},
	}
	if !reflect.DeepEqual(patch, want) {
		t.Fatalf("patch = %#v, want %#v", patch, want)
	}
}

func TestAcceptedPublicationGenresUsesBoundRecordingThenReleaseThenRecordingArtists(t *testing.T) {
	const recordingGenre = `[{"id":"00000000-0000-4000-8000-000000000001","name":"recording genre"}]`
	const releaseGenre = `[{"id":"00000000-0000-4000-8000-000000000002","name":"release genre"}]`
	const artistA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const artistB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	context := publicationTagProjectionFixture()
	context.Position.RecordingProviderKey = "recording-key"
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Fields: json.RawMessage(`{"genres":` + recordingGenre + `,"artist-credit":[]}`), FieldEvidence: json.RawMessage(`{"genres":{}}`)}
	context.Release.Fields = json.RawMessage(`{"genres":` + releaseGenre + `}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"genres": {}}
	genres, _, err := acceptedPublicationGenresWithScope(context, map[string]json.RawMessage{"genres": json.RawMessage(releaseGenre)})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(genres, []librarymetadata.GenreReference{{ID: "00000000-0000-4000-8000-000000000001", SourceName: "recording genre", Name: "Recording Genre"}}) {
		t.Fatalf("recording genre winner = %#v", genres)
	}
	context.Recording.Fields = json.RawMessage(`{"genres":[]}`)
	genres, _, err = acceptedPublicationGenresWithScope(context, map[string]json.RawMessage{"genres": json.RawMessage(releaseGenre)})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(genres, []librarymetadata.GenreReference{{ID: "00000000-0000-4000-8000-000000000002", SourceName: "release genre", Name: "Release Genre"}}) {
		t.Fatalf("release genre fallback = %#v", genres)
	}

	context.Recording.Fields = json.RawMessage(`{"artist-credit":[{"name":"A","artist":{"id":"` + artistA + `"}},{"name":"B","artist":{"id":"` + artistB + `"}}]}`)
	context.Recording.FieldEvidence = json.RawMessage(`{"artist-credit":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)
	context.Release.Fields = json.RawMessage(`{}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{}
	artistEnvelope := func(mbid string) FirstPublicationGenreArtist {
		return FirstPublicationGenreArtist{
			ArtistID: uuid.MustParse(mbid),
			MBID:     &mbid,
			Metadata: librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopeArtist, Desired: map[string]librarymetadata.FieldValue{}},
		}
	}
	other := artistEnvelope(uuid.NewString())
	other.Metadata.Desired["genre"] = resolutionGenreValue("Other")
	context.GenreArtists = []FirstPublicationGenreArtist{other, artistEnvelope(artistB), artistEnvelope(artistA)}
	context.ArtistEntities = []MatchingProjectionEntity{
		{Kind: "artist", ProviderKey: artistA, Fields: json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000003","name":"artist one"},{"id":"00000000-0000-4000-8000-000000000004","name":"shared"}]}`), FieldEvidence: json.RawMessage(`{"genres":{}}`)},
		{Kind: "artist", ProviderKey: artistB, Fields: json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000004","name":"shared"},{"id":"00000000-0000-4000-8000-000000000005","name":"artist two"}]}`), FieldEvidence: json.RawMessage(`{"genres":{}}`)},
	}
	genres, _, err = acceptedPublicationGenresWithScope(context, map[string]json.RawMessage{})
	if err != nil {
		t.Fatal(err)
	}
	want := []librarymetadata.GenreReference{
		{ID: "00000000-0000-4000-8000-000000000003", SourceName: "artist one", Name: "Artist One"},
		{ID: "00000000-0000-4000-8000-000000000004", SourceName: "shared", Name: "Shared"},
		{ID: "00000000-0000-4000-8000-000000000005", SourceName: "artist two", Name: "Artist Two"},
		{ID: "00000000-0000-4000-8000-000000000001", SourceName: "Other", Name: "Other"},
	}
	if !reflect.DeepEqual(genres, want) {
		t.Fatalf("artist genre union = %#v, want %#v", genres, want)
	}
	context.GenreArtists[2].Metadata.Desired["genre"] = librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
	genres, _, err = acceptedRecordingArtistGenres(context)
	if err != nil || !reflect.DeepEqual(genres, want[1:]) {
		t.Fatalf("clearing A must keep B's shared genre: %v, %v", genres, err)
	}
	patch := map[string][]string{"GENRE": {"Shared", "Artist Two", "Other"}}
	before, err := context.RefreshGenreArtistDigest(patch)
	if err != nil {
		t.Fatal(err)
	}
	context.GenreArtists[2].MetadataRevision++
	after, err := context.RefreshGenreArtistDigest(patch)
	if err != nil || before == after {
		t.Fatalf("GENRE refresh ignored cleared artist revision: %v", err)
	}
	if digest, err := context.RefreshGenreArtistDigest(map[string][]string{"TITLE": {"Title"}}); err != nil || digest != "" {
		t.Fatalf("unrelated refresh depends on genre artists: %q, %v", digest, err)
	}
}

func TestPublicationTagGenreRecordingScopePrecedesReleaseManualGenre(t *testing.T) {
	for _, releaseGenre := range []string{
		`{"state":"value","value":[{"id":"00000000-0000-4000-8000-000000000002","source_name":"release","name":"Release"}],"authority":"manual","provenance":{"kind":"manual"}}`,
		`{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}`,
	} {
		t.Run(releaseGenre, func(t *testing.T) {
			context := publicationTagProjectionFixture()
			context.Release.Fields = json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000002","name":"provider release"}]}`)
			context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"genres": {}}
			context.Position.RecordingProviderKey = "recording-key"
			context.RecordingBound = true
			context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Fields: json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000001","name":"recording provider"}]}`), FieldEvidence: json.RawMessage(`{"genres":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}
			context.ReleaseOwner.Metadata = json.RawMessage(`{"local_metadata":{"version":1,"scope":"release","desired":{"genre":` + releaseGenre + `}}}`)

			patch, err := BuildPublicationProviderCanonicalTagPatch(context)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(patch["GENRE"], []string{"Recording Provider"}) {
				t.Fatalf("genre patch = %#v, want recording provider genre", patch["GENRE"])
			}
		})
	}
}

func TestPublicationTagRecordingManualAbsentUsesRecordingProviderBeforeRelease(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000002","name":"provider release"}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"genres": {}}
	context.Position.RecordingProviderKey = "recording-key"
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Fields: json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000001","name":"recording provider"}]}`), FieldEvidence: json.RawMessage(`{"genres":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}
	context.RecordingOwner.Metadata = json.RawMessage(`{"local_metadata":{"version":1,"scope":"recording","desired":{"genre":{"state":"absent","authority":"manual","provenance":{"kind":"manual"}}}}}`)

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(patch["GENRE"], []string{"Recording Provider"}) {
		t.Fatalf("genre patch = %#v, want recording provider genre", patch["GENRE"])
	}
}

func TestPublicationTagReachedRecordingExplicitEmptyClearsGenre(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Position.RecordingProviderKey = "recording-key"
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Fields: json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000001","name":"recording provider"}]}`), FieldEvidence: json.RawMessage(`{"genres":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}
	context.RecordingOwner.Metadata = json.RawMessage(`{"local_metadata":{"version":1,"scope":"recording","desired":{"genre":{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}}}}`)

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	genres, exists := patch["GENRE"]
	if !exists || genres == nil || len(genres) != 0 {
		t.Fatalf("genre patch = %#v, want explicit empty GENRE patch", patch)
	}
}

func TestPublicationTagReachedReleaseManualGenreOverridesReleaseProvider(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000001","name":"provider release"}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"genres": {}}
	context.ReleaseOwner.Metadata = json.RawMessage(`{"local_metadata":{"version":1,"scope":"release","desired":{"genre":{"state":"value","value":[{"id":"00000000-0000-4000-8000-000000000002","source_name":"manual release","name":"Manual Release"}],"authority":"manual","provenance":{"kind":"manual"}}}}}`)

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(patch["GENRE"], []string{"Manual Release"}) {
		t.Fatalf("genre patch = %#v, want reached release manual genre", patch["GENRE"])
	}
}

func TestAcceptedPublicationGenresDoesNotUseUnboundRecordingOrReleaseArtists(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Position.RecordingProviderKey = "recording-key"
	context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Fields: json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000001","name":"not bound"}]}`), FieldEvidence: json.RawMessage(`{"genres":{}}`)}
	context.ArtistEntities = []MatchingProjectionEntity{{Kind: "artist", ProviderKey: "release-artist", Fields: json.RawMessage(`{"genres":[{"id":"00000000-0000-4000-8000-000000000002","name":"not recording artist"}]}`), FieldEvidence: json.RawMessage(`{"genres":{}}`)}}
	genres, _, err := acceptedPublicationGenresWithScope(context, map[string]json.RawMessage{"artist-credit": json.RawMessage(`[{"name":"X","artist":{"id":"release-artist"}}]`)})
	if err != nil {
		t.Fatal(err)
	}
	if len(genres) != 0 {
		t.Fatalf("unbound/non-recording genres = %#v, want none", genres)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchRequiresTopLevelEvidenceForLabelAndGenres(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"label-info":[{"label":{"name":"Unaccepted"},"catalog-number":"UNACCEPTED"}],"genres":[{"name":"Unaccepted"}]}`)
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("patch without top-level field evidence = %#v, want empty", patch)
	}

	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"label-info": {}, "genres": {}}
	context.Release.Fields = json.RawMessage(`{"label-info":null,"genres":null}`)
	patch, err = BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("patch for accepted null optional fields = %#v, want empty", patch)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchRejectsMalformedLabelAndGenreShapes(t *testing.T) {
	for _, fields := range []string{
		`{"label-info":{}}`,
		`{"label-info":[{"label":{"name":42}}]}`,
		`{"label-info":[{"catalog-number":42}]}`,
		`{"genres":{}}`,
		`{"genres":[{"id":"00000000-0000-4000-8000-000000000001","name":42}]}`,
		`{"genres":[{"name":"missing id"}]}`,
		`{"genres":[{"id":"00000000-0000-0000-0000-000000000000","name":"Rock"}]}`,
		`{"genres":[{"id":"00000000-0000-4000-8000-000000000001","name":"   "}]}`,
	} {
		t.Run(fields, func(t *testing.T) {
			context := publicationTagProjectionFixture()
			context.Release.Fields = json.RawMessage(fields)
			context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"label-info": {}, "genres": {}}
			if _, err := BuildPublicationProviderCanonicalTagPatch(context); err == nil {
				t.Fatal("expected malformed accepted field shape to be rejected")
			}
		})
	}
}

func TestBuildPublicationProviderCanonicalTagPatchProjectsOnlyAcceptedReleaseBarcodeCountryAndStatus(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"barcode":"  0123456789  ","country":"XW","status":"non-official"}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"barcode": {}, "country": {}, "status": {}}
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"BARCODE": {"  0123456789  "}, "RELEASECOUNTRY": {"XW"}, "RELEASESTATUS": {"non-official"}}
	if !reflect.DeepEqual(patch, want) {
		t.Fatalf("patch = %#v, want %#v", patch, want)
	}

	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{}
	patch, err = BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("patch without field evidence = %#v, want empty", patch)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchRejectsMalformedAcceptedReleaseScalars(t *testing.T) {
	for _, field := range []string{"barcode", "country", "status"} {
		t.Run(field, func(t *testing.T) {
			context := publicationTagProjectionFixture()
			context.Release.Fields = json.RawMessage(`{"` + field + `":42}`)
			context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{field: {}}
			if _, err := BuildPublicationProviderCanonicalTagPatch(context); err == nil {
				t.Fatal("expected accepted non-string scalar to be rejected")
			}
		})
	}
}

func TestBuildPublicationProviderCanonicalTagPatchNeverDeletesReleaseScalars(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"barcode":"","country":null}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"barcode": {}, "country": {}, "status": {}}
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("patch for empty, null, and missing scalars = %#v, want empty", patch)
	}
	current := map[string][]string{
		"BARCODE": {"existing barcode"}, "RELEASECOUNTRY": {"existing country"}, "RELEASESTATUS": {"existing status"},
	}
	updated, err := publication.ApplyProviderTagPatch(current, patch, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(updated, current) {
		t.Fatalf("current tags after empty scalar patch = %#v, want %#v", updated, current)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchRequiresEvidenceAndBoundValidRecording(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.ProviderKey = "11111111-1111-4111-8111-111111111111"
	context.Release.Fields = json.RawMessage(`{"date":"2001","release-group":{"id":"22222222-2222-4222-8222-222222222222"}}`)
	context.Recording = &MatchingProjectionEntity{
		Kind: "recording", ProviderKey: "33333333-3333-4333-8333-333333333333", Fields: json.RawMessage(`{"isrcs":["USAAA0100001"]}`),
		FieldEvidence: json.RawMessage(`{"isrcs":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`),
	}
	context.Position.RecordingProviderKey = context.Recording.ProviderKey
	context.RecordingBound = false

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"MUSICBRAINZ_ALBUMID": {context.Release.ProviderKey}}
	if !reflect.DeepEqual(patch, want) {
		t.Fatalf("patch with unbound recording and no field evidence = %#v, want %#v", patch, want)
	}

	context.Release.ProviderKey = "not-an-mbid"
	patch, err = BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("patch with invalid accepted release identity = %#v, want no identity tags", patch)
	}

	context.Release.ProviderKey = "11111111-1111-4111-8111-111111111111"
	context.Position.RecordingProviderKey = "not-an-mbid"
	context.Recording.ProviderKey = "not-an-mbid"
	context.RecordingBound = true
	patch, err = BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	want = map[string][]string{"MUSICBRAINZ_ALBUMID": {context.Release.ProviderKey}}
	if !reflect.DeepEqual(patch, want) {
		t.Fatalf("patch with invalid bound recording identity = %#v, want %#v", patch, want)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchRejectsMalformedAcceptedFieldShapes(t *testing.T) {
	tests := []struct {
		name      string
		fields    json.RawMessage
		evidence  map[string]catalogdb.FieldEvidence
		recording *MatchingProjectionEntity
	}{
		{name: "release date", fields: json.RawMessage(`{"date":42}`), evidence: map[string]catalogdb.FieldEvidence{"date": {}}},
		{name: "release group", fields: json.RawMessage(`{"release-group":[]}`), evidence: map[string]catalogdb.FieldEvidence{"release-group": {}}},
		{name: "isrcs", fields: json.RawMessage(`{}`), recording: &MatchingProjectionEntity{Kind: "recording", ProviderKey: "33333333-3333-4333-8333-333333333333", Fields: json.RawMessage(`{"isrcs":{"bad":true}}`), FieldEvidence: json.RawMessage(`{"isrcs":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			context := publicationTagProjectionFixture()
			context.Release.Fields = test.fields
			context.Release.FieldEvidence = test.evidence
			context.Position.RecordingProviderKey = "33333333-3333-4333-8333-333333333333"
			context.RecordingBound = test.recording != nil
			context.Recording = test.recording
			_, err := BuildPublicationProviderCanonicalTagPatch(context)
			if err == nil {
				t.Fatal("expected malformed accepted field shape to be rejected")
			}
		})
	}
}

func TestBuildPublicationProviderCanonicalTagPatchDoesNotUseUnboundRecording(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Fields: json.RawMessage(`{"title":"accepted recording title"}`), FieldEvidence: json.RawMessage(`{"title":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("patch = %#v, want no unbound-recording fallback", patch)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchFansOutAcceptedCredits(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"title":"Album","artist-credit":[{"name":"Credited Artist","joinphrase":" & ","artist":{"id":"11111111-1111-4111-8111-111111111111"}}],"normalized_tracks":[{"medium":1,"position":2,"recording_provider_key":"recording-key","artist-credit":[{"name":"Track Credit","joinphrase":" feat. ","artist":{"id":"22222222-2222-4222-8222-222222222222"}}]}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"title": {}, "artist-credit": {}, "normalized_tracks": {}}
	context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey = 1, 2, "recording-key"
	context.RecordingBound = true
	context.ArtistEntities = []MatchingProjectionEntity{
		{Kind: "artist", ProviderKey: "11111111-1111-4111-8111-111111111111", Name: "not-fields-name", Complete: true, Fields: json.RawMessage(`{"name":"Canonical Album Artist"}`), FieldEvidence: json.RawMessage(`{"name":{}}`)},
		{Kind: "artist", ProviderKey: "22222222-2222-4222-8222-222222222222", Name: "not-fields-name", Complete: true, Fields: json.RawMessage(`{"name":"Canonical Track Artist"}`), FieldEvidence: json.RawMessage(`{"name":{}}`)},
	}

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"ALBUM": {"Album"}, "ALBUMARTIST": {"Credited Artist & "}, "ALBUMARTISTS": {"Canonical Album Artist"},
		"ALBUMARTISTSORT": {"Canonical Album Artist"}, "ALBUMARTISTSSORT": {"Canonical Album Artist"},
		"MUSICBRAINZ_ALBUMARTISTID": {"11111111-1111-4111-8111-111111111111"},
		"ARTIST":                    {"Track Credit feat. "}, "ARTISTS": {"Canonical Track Artist"},
		"ARTISTSORT": {"Canonical Track Artist"}, "ARTISTSSORT": {"Canonical Track Artist"},
		"MUSICBRAINZ_ARTISTID": {"22222222-2222-4222-8222-222222222222"},
	}
	if !reflect.DeepEqual(patch, want) {
		t.Fatalf("patch = %#v, want %#v", patch, want)
	}
}

func TestCanonicalCreditsPrefersPresentBoundLocalIdentityOverProviderFallback(t *testing.T) {
	const artistKey = "11111111-1111-4111-8111-111111111111"
	credit := FrozenArtistCredit{ArtistProviderKey: artistKey, Name: "Same Artist"}
	facts := []PublicationProviderTagArtist{{
		ProviderKey:      artistKey,
		Name:             "Local Artist",
		ProviderMetadata: json.RawMessage(`{"disambiguation":"provider identity"}`),
		Metadata:         json.RawMessage(`{"disambiguation":"local identity","local_metadata":{"version":1,"scope":"artist","desired":{"sort_name":{"state":"value","value":"Artist, Same","authority":"manual","provenance":{"kind":"manual"}}}}}`),
	}}

	credits, err := canonicalCredits([]FrozenArtistCredit{credit}, nil, facts)
	if err != nil {
		t.Fatal(err)
	}
	if len(credits) != 1 || credits[0].ArtistName != "Local Artist" || credits[0].Disambiguation != "local identity" || credits[0].SortName != "Artist, Same" {
		t.Fatalf("bound artist credit = %#v, want local name, disambiguation, and sort name", credits)
	}

	entities := []MatchingProjectionEntity{{
		Kind: "artist", ProviderKey: artistKey,
		Fields:        json.RawMessage(`{"disambiguation":"accepted identity"}`),
		FieldEvidence: json.RawMessage(`{"disambiguation":{}}`),
	}}
	credits, err = canonicalCredits([]FrozenArtistCredit{credit}, entities, facts)
	if err != nil {
		t.Fatal(err)
	}
	if credits[0].ArtistName != "Local Artist" || credits[0].Disambiguation != "local identity" {
		t.Fatalf("accepted projection identity = %#v, want bound local identity", credits[0])
	}

	facts[0].Metadata = json.RawMessage(`{"disambiguation":"","local_metadata":{"version":1,"scope":"artist","desired":{}}}`)
	credits, err = canonicalCredits([]FrozenArtistCredit{credit}, entities, facts)
	if err != nil {
		t.Fatal(err)
	}
	if credits[0].Disambiguation != "" {
		t.Fatalf("explicit local empty disambiguation = %q, want empty over provider value", credits[0].Disambiguation)
	}

	facts[0].Metadata = json.RawMessage(`{"disambiguation":null,"local_metadata":{"version":1,"scope":"artist","desired":{}}}`)
	credits, err = canonicalCredits([]FrozenArtistCredit{credit}, entities, facts)
	if err != nil {
		t.Fatal(err)
	}
	if credits[0].Disambiguation != "accepted identity" {
		t.Fatalf("legacy-null local disambiguation = %q, want accepted provider fallback", credits[0].Disambiguation)
	}

	facts[0].Metadata = json.RawMessage(`{"disambiguation":7}`)
	if _, err := canonicalCredits([]FrozenArtistCredit{credit}, entities, facts); err == nil {
		t.Fatal("malformed local disambiguation was silently ignored")
	}
}

func TestFirstPublicationArtistDisambiguationDigestTracksProjectionIdentity(t *testing.T) {
	credits := []librarymetadata.ArtistCredit{{ArtistID: "artist", Disambiguation: "first"}}
	first, err := firstPublicationArtistDisambiguationDigest(credits)
	if err != nil {
		t.Fatal(err)
	}
	credits[0].Disambiguation = "second"
	second, err := firstPublicationArtistDisambiguationDigest(credits)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("artist disambiguation did not affect first-publication context digest")
	}
}

func TestBuildPublicationProviderCanonicalTagPatchOmitsUnsupportedEmptyAndNullValuesWithoutMutation(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Name = "fallback must not be used"
	context.Release.Fields = json.RawMessage(`{"title":"  ","artist-credit":null,"normalized_tracks":[{"medium":1,"position":2,"recording_provider_key":"recording-key","title":""}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"title": {}, "artist-credit": {}, "normalized_tracks": {}}
	context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey = 1, 2, "recording-key"
	context.Recording = &MatchingProjectionEntity{Kind: "recording", ProviderKey: "recording-key", Name: "must not fill accepted empty track title", Fields: json.RawMessage(`{"title":"recording fallback"}`), FieldEvidence: json.RawMessage(`{"title":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`)}
	before, err := json.Marshal(context)
	if err != nil {
		t.Fatal(err)
	}

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(context)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 0 {
		t.Fatalf("patch = %#v, want no deletion values", patch)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("builder mutated its accepted context")
	}
}

func TestBuildPublicationProviderTagProtectionCoversAddedProviderTagFootprints(t *testing.T) {
	context := &PublicationProviderTagContext{}
	context.ReleaseOwner.Metadata = json.RawMessage(`{"local_metadata":{"version":1,"scope":"release","desired":{"release_date":{"state":"value","value":"2000","authority":"manual","provenance":{"kind":"manual"}},"release_group_mbid":{"state":"absent","authority":"manual","provenance":{"kind":"manual"}},"barcode":{"state":"value","value":"0123","authority":"manual","provenance":{"kind":"manual"}},"release_country":{"state":"value","value":"XW","authority":"manual","provenance":{"kind":"manual"}},"release_status":{"state":"absent","authority":"manual","provenance":{"kind":"manual"}}}}}`)
	context.RecordingOwner.Metadata = json.RawMessage(`{"local_metadata":{"version":1,"scope":"recording","desired":{"recording_mbid":{"state":"value","value":"33333333-3333-4333-8333-333333333333","authority":"manual","provenance":{"kind":"manual"}},"isrc":{"state":"value","value":["USAAA0000001"],"authority":"manual","provenance":{"kind":"manual"}}}}}`)

	protection, err := BuildPublicationProviderTagProtection(context)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"BARCODE", "ISRC", "MUSICBRAINZ_RELEASEGROUPID", "MUSICBRAINZ_TRACKID", "RELEASECOUNTRY", "RELEASEDATE", "RELEASESTATUS"}
	if !reflect.DeepEqual(protection.Keys, want) {
		t.Fatalf("protected keys = %#v, want %#v", protection.Keys, want)
	}
	if !reflect.DeepEqual(protection.ManualAbsentFields, []string{"release_group_mbid", "release_status"}) {
		t.Fatalf("manual absent fields = %#v", protection.ManualAbsentFields)
	}
}

func TestBuildPublicationProviderTagProtectionUsesDistinctDateAndSubtitleFootprints(t *testing.T) {
	context := &PublicationProviderTagContext{}
	context.ReleaseOwner.Metadata = json.RawMessage(`{"local_metadata":{"version":1,"scope":"release","desired":{"release_date":{"state":"absent","authority":"manual","provenance":{"kind":"manual"}},"release_version":{"state":"absent","authority":"manual","provenance":{"kind":"manual"}}}}}`)
	context.PositionOwner.Owner.Metadata = json.RawMessage(`{"local_metadata":{"version":1,"scope":"position","desired":{"recording_date":{"state":"absent","authority":"manual","provenance":{"kind":"manual"}},"subtitle":{"state":"absent","authority":"manual","provenance":{"kind":"manual"}}}}}`)

	protection, err := BuildPublicationProviderTagProtection(context)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ALBUMVERSION", "DATE", "RELEASEDATE", "SUBTITLE"}
	if !reflect.DeepEqual(protection.Keys, want) {
		t.Fatalf("protected keys = %#v, want %#v", protection.Keys, want)
	}
	wantAbsent := []string{"recording_date", "release_date", "release_version", "subtitle"}
	if !reflect.DeepEqual(protection.ManualAbsentFields, wantAbsent) {
		t.Fatalf("manual absent fields = %#v, want %#v", protection.ManualAbsentFields, wantAbsent)
	}
}

func TestBuildPublicationProviderCanonicalTagPatchProjectsExactMediaTotalsAndNativeTrackID(t *testing.T) {
	const releaseKey = "11111111-1111-4111-8111-111111111111"
	const trackMBID = "77777777-7777-4777-8777-777777777777"
	const recordingKey = "33333333-3333-4333-8333-333333333333"
	const secondTrackMBID = "88888888-8888-4888-8888-888888888888"
	const secondRecordingKey = "99999999-9999-4999-8999-999999999999"
	trackID := musicbrainz.ReleaseTrackID(releaseKey, trackMBID)
	secondTrackID := musicbrainz.ReleaseTrackID(releaseKey, secondTrackMBID)
	context := publicationTagProjectionFixture()
	context.Release.ProviderKey = releaseKey
	context.Release.Fields = json.RawMessage(`{"media":[{"format":"CD","title":"Disc One","tracks":[{"id":"` + trackMBID + `","position":1,"recording":{"id":"` + recordingKey + `"}}]},{"format":"DVD","title":"Disc Two","tracks":[{"id":"` + secondTrackMBID + `","recording":{"id":"` + secondRecordingKey + `"}}]}],"normalized_tracks":[{"id":"` + trackID.String() + `","medium":0,"position":0,"musicbrainz_position":1,"recording_provider_key":"` + recordingKey + `"},{"id":"` + secondTrackID.String() + `","medium":1,"position":0,"musicbrainz_position":1,"recording_provider_key":"` + secondRecordingKey + `"}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"media": {}, "normalized_tracks": {}, "__tracks": {}}
	context.Position = catalogdb.MatchingReleaseTrack{ID: trackID, Medium: 0, Position: 0, DisplayedNumber: "2", RecordingProviderKey: recordingKey}
	context.Release.Tracks = []catalogdb.MatchingReleaseTrack{
		context.Position,
		{ID: secondTrackID, Medium: 1, Position: 0, DisplayedNumber: "1", RecordingProviderKey: secondRecordingKey},
	}

	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"MUSICBRAINZ_ALBUMID":        {releaseKey},
		"MUSICBRAINZ_RELEASETRACKID": {trackMBID},
		"MEDIA":                      {"CD"},
		"DISCSUBTITLE":               {"Disc One"},
		"DISCNUMBER":                 {"1"},
		"DISCTOTAL":                  {"2"},
		"TRACKNUMBER":                {"1"},
		"TRACKTOTAL":                 {"1"},
	}
	if !reflect.DeepEqual(patch, want) {
		t.Fatalf("patch = %#v, want %#v", patch, want)
	}

	// A nonnumeric provider label does not affect the tag or the path.
	context.Position.DisplayedNumber = "A1"
	for _, tc := range []struct {
		name     string
		position int
		musicPos string
		want     string
		stale    bool
	}{
		{name: "normalized first after pregap", position: 1, musicPos: `,"musicbrainz_position":1`, want: "1"},
		{name: "normalized pregap", musicPos: `,"musicbrainz_position":0`, want: "0"},
		{name: "normalized explicit numeric position", position: 4, musicPos: `,"musicbrainz_position":7`, want: "7"},
		{name: "unknown despite catalog ordinal", position: 4},
		{name: "invalid position", musicPos: `,"musicbrainz_position":-1`},
		{name: "stale evidence", musicPos: `,"musicbrainz_position":1`, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			context := context
			context.Release.Fields = json.RawMessage(fmt.Sprintf(`{"normalized_tracks":[{"id":%q,"medium":0,"position":%d,"recording_provider_key":%q%s}]}`, trackID.String(), tc.position, recordingKey, tc.musicPos))
			context.Position.Position = tc.position
			if tc.stale {
				context.Position.FetchOrder++
			}
			context.Release.Tracks = []catalogdb.MatchingReleaseTrack{context.Position}
			patch, err := BuildPublicationProviderCanonicalTagPatch(context)
			if err != nil {
				t.Fatal(err)
			}
			compared, err := libraryTagComparisonMusicBrainzTags(context.Release, context.Position, nil)
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			if tc.want != "" {
				want = []string{tc.want}
			}
			if !reflect.DeepEqual(patch["TRACKNUMBER"], want) || !reflect.DeepEqual(compared["TRACKNUMBER"], want) {
				t.Fatalf("publication = %v, comparison = %v, want %v", patch["TRACKNUMBER"], compared["TRACKNUMBER"], want)
			}
			base := map[string]string{"TRACK_NUMBER": "12"}
			tokens := BuildMusicBrainzPublicationPathTokens(&context, base, nil)
			if got, present := tokens["TRACK_NUMBER"]; got != tc.want || present != (tc.want != "") {
				t.Fatalf("TRACK_NUMBER = %q, present = %t", got, present)
			}
			protected := BuildMusicBrainzPublicationPathTokens(&context, base, []string{"TRACKNUMBER"})
			if got := protected["TRACK_NUMBER"]; got != "12" {
				t.Fatalf("protected TRACK_NUMBER = %q", got)
			}
		})
	}
}

func TestBuildPublicationProviderCanonicalTagPatchClearsExplicitEmptyCredits(t *testing.T) {
	context := publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"artist-credit":[]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"artist-credit": {}}
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ALBUMARTIST", "ALBUMARTISTS", "MUSICBRAINZ_ALBUMARTISTID", "ALBUMARTISTSORT", "ALBUMARTISTSSORT"} {
		values, exists := patch[key]
		if !exists || values == nil || len(values) != 0 {
			t.Fatalf("explicit empty release credits did not clear %s: %#v", key, patch)
		}
	}

	context = publicationTagProjectionFixture()
	context.Release.Fields = json.RawMessage(`{"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"recording-key","artist-credit":[]}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"normalized_tracks": {}}
	context.Position = catalogdb.MatchingReleaseTrack{Medium: 0, Position: 0, RecordingProviderKey: "recording-key"}
	patch, err = BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ARTIST", "ARTISTS", "MUSICBRAINZ_ARTISTID", "ARTISTSORT", "ARTISTSSORT"} {
		values, exists := patch[key]
		if !exists || values == nil || len(values) != 0 {
			t.Fatalf("explicit empty position credits did not clear %s: %#v", key, patch)
		}
	}
}

func TestProviderPatchDoesNotClearUnknownReleaseCredits(t *testing.T) {
	for _, input := range []struct {
		name   string
		fields string
	}{
		{name: "omitted", fields: `{}`},
		{name: "null", fields: `{"artist-credit":null}`},
		{name: "no linked artist", fields: `{"artist-credit":[{"name":"Unlinked credit"}]}`},
	} {
		t.Run(input.name, func(t *testing.T) {
			context := publicationTagProjectionFixture()
			context.Release.Fields = json.RawMessage(input.fields)
			context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"__credits": {}}
			if input.name != "omitted" {
				context.Release.FieldEvidence["artist-credit"] = catalogdb.FieldEvidence{}
			}
			patch, err := BuildPublicationProviderCanonicalTagPatch(context)
			if err != nil {
				t.Fatal(err)
			}
			if _, exists := patch["ALBUMARTIST"]; exists {
				t.Fatalf("unknown album artist produced a patch: %#v", patch)
			}
		})
	}
}

func TestBuildPublicationProviderCanonicalTagPatchUsesDirectRecordingRelationsAndEmbeddedFallback(t *testing.T) {
	const recordingKey = "33333333-3333-4333-8333-333333333333"
	const artistID = "44444444-4444-4444-8444-444444444444"
	const workID = "55555555-5555-4555-8555-555555555555"
	context := publicationTagProjectionFixture()
	context.Position.RecordingProviderKey = recordingKey
	context.RecordingBound = true
	context.Recording = &MatchingProjectionEntity{
		Kind: "recording", ProviderKey: recordingKey,
		Fields:        json.RawMessage(`{"isrcs":["USAAA0000001"],"relations":[{"target-type":"work","type":"performance","work":{"id":"` + workID + `","title":"Work","relations":[{"target-type":"artist","type":"composer","artist":{"id":"` + artistID + `","name":"Composer"}}]}}]}`),
		FieldEvidence: json.RawMessage(`{"isrcs":{},"relations":{},"__direct_recording_lookup":{"authority":3,"fetch_order":1}}`),
	}
	patch, err := BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string][]string{
		"MUSICBRAINZ_TRACKID":    {recordingKey},
		"ISRC":                   {"USAAA0000001"},
		"WORK":                   {"Work"},
		"MUSICBRAINZ_WORKID":     {workID},
		"COMPOSER":               {"Composer"},
		"MUSICBRAINZ_COMPOSERID": {artistID},
	} {
		if !reflect.DeepEqual(patch[key], want) {
			t.Errorf("%s = %#v, want %#v", key, patch[key], want)
		}
	}

	context = publicationTagProjectionFixture()
	trackID := uuid.New()
	context.Release.Fields = json.RawMessage(`{"normalized_tracks":[{"id":"` + trackID.String() + `","medium":0,"position":0,"recording_provider_key":"` + recordingKey + `","recording":{"isrcs":["USAAA0000002"]}}]}`)
	context.Release.FieldEvidence = map[string]catalogdb.FieldEvidence{"normalized_tracks": {}}
	context.Position = catalogdb.MatchingReleaseTrack{ID: trackID, Medium: 0, Position: 0, RecordingProviderKey: recordingKey}
	context.RecordingBound = false
	patch, err = BuildPublicationProviderCanonicalTagPatch(context)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(patch["ISRC"], []string{"USAAA0000002"}) {
		t.Fatalf("embedded exact position ISRC = %#v", patch["ISRC"])
	}
	if _, exists := patch["MUSICBRAINZ_TRACKID"]; exists {
		t.Fatal("unbound embedded recording produced a provider-wide recording identity")
	}
}

func publicationTagProjectionFixture() PublicationProviderTagContext {
	return PublicationProviderTagContext{
		Release:  catalogdb.MatchingRelease{Fields: json.RawMessage(`{}`), FieldEvidence: map[string]catalogdb.FieldEvidence{}},
		Position: catalogdb.MatchingReleaseTrack{},
	}
}
