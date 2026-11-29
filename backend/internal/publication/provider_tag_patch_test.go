package publication

import (
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

func TestStructuredProviderPatchClearsUnpairedIDsAndRespectsManualPerformerGroup(t *testing.T) {
	projection := ProjectProviderCanonicalTagValues(ProviderCanonicalTagValues{
		OutputContainer: AudioContainerFLAC,
		PositionFields: map[string]librarymetadata.FieldValue{
			"works": {State: librarymetadata.StateValue, Value: []librarymetadata.Work{{Name: "New work"}}},
			"contributors": {State: librarymetadata.StateValue, Value: []librarymetadata.Contributor{
				{Name: "New composer", Role: "composer"}, {Name: "New player", Role: "performer", Instrument: "guitar"},
			}},
		},
	})
	current := map[string][]string{
		"WORK": {"Old work"}, "MUSICBRAINZ_WORKID": {"old-work-id"},
		"COMPOSER": {"Old composer"}, "MUSICBRAINZ_COMPOSERID": {"old-composer-id"},
		"PERFORMER:PIANO": {"Manual player"}, "MUSICBRAINZ_PERFORMERID:PIANO": {"manual-player-id"},
	}
	for _, key := range []string{"MUSICBRAINZ_WORKID", "MUSICBRAINZ_COMPOSERID", "MUSICBRAINZ_PERFORMERID:GUITAR"} {
		if got := projection.Tags[key]; !reflect.DeepEqual(got, []string{}) {
			t.Errorf("%s = %q, want explicit deletion", key, got)
		}
	}
	if got := projection.Tags["PERFORMER:GUITAR"]; !reflect.DeepEqual(got, []string{"New player"}) {
		t.Fatalf("provider performer = %q, want FLAC representation", got)
	}
	got, err := ApplyProviderTagPatch(current, projection.Tags, []string{"MUSICBRAINZ_PERFORMERID"})
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := got["PERFORMER:GUITAR"]; exists || !reflect.DeepEqual(got["PERFORMER:PIANO"], []string{"Manual player"}) {
		t.Fatalf("provider performer overrode the manual contributor group: %#v", got)
	}
}

func TestApplyProviderTagPatchProtectsCurrentAndOnlyAppliesExplicitKeys(t *testing.T) {
	current := map[string][]string{
		"ARTIST":   {"manual", "credit"},
		"ALBUM":    {"album"},
		"X-LEGACY": {},
		"LYRICS":   {"existing lyrics"},
	}
	patch := map[string][]string{
		"ARTIST": {"provider"},
		"TITLE":  {"track"},
		"GENRE":  {},
	}
	got, err := ApplyProviderTagPatch(current, patch, []string{"ARTIST", "MUSICBRAINZ_ARTISTID"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"ARTIST":   {"manual", "credit"},
		"ALBUM":    {"album"},
		"TITLE":    {"track"},
		"GENRE":    {},
		"X-LEGACY": {},
		"LYRICS":   {"existing lyrics"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ApplyProviderTagPatch() = %#v, want %#v", got, want)
	}
	patch["TITLE"][0] = "changed"
	current["ALBUM"][0] = "changed"
	if got["TITLE"][0] != "track" || got["ALBUM"][0] != "album" {
		t.Fatal("result shares mutable slices with inputs")
	}
}

func TestApplyProviderTagPatchDoesNotReintroduceProtectedAbsenceOrDeleteOmissions(t *testing.T) {
	got, err := ApplyProviderTagPatch(map[string][]string{"ALBUM": {"current"}}, map[string][]string{"TITLE": {"new"}, "ARTIST": {"provider must not introduce"}}, []string{"ARTIST"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["ARTIST"]; ok {
		t.Fatal("protected absent key was introduced")
	}
	if !reflect.DeepEqual(got["ALBUM"], []string{"current"}) {
		t.Fatal("omitted provider field deleted current key")
	}
}

func TestApplyProviderTagPatchValidatesAndClonesEmptyValues(t *testing.T) {
	got, err := ApplyProviderTagPatch(map[string][]string{"COMMENT": nil, "X-EMPTY": {}, "X-NIL": nil}, map[string][]string{"GENRE": {}, "COMMENT": {"音楽", "ambient"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["GENRE"] == nil || len(got["GENRE"]) != 0 || got["X-EMPTY"] == nil || len(got["X-EMPTY"]) != 0 {
		t.Fatal("explicit empty slice was not preserved as a non-nil slice")
	}
	if value, exists := got["X-NIL"]; !exists || value != nil {
		t.Fatal("CURRENT nil slice was not preserved")
	}
	if got["COMMENT"][0] != "音楽" {
		t.Fatal("multivalue order or Unicode was not preserved")
	}

	for _, test := range []struct {
		name string
		key  string
		vals []string
	}{
		{name: "nil values", key: "GENRE", vals: nil},
		{name: "lyrics", key: "LYRICS", vals: []string{"overwrite"}},
		{name: "unknown", key: "X-UNKNOWN", vals: []string{"value"}},
		{name: "lowercase", key: "genre", vals: []string{"value"}},
		{name: "whitespace", key: " GENRE", vals: []string{"value"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ApplyProviderTagPatch(map[string][]string{}, map[string][]string{test.key: test.vals}, nil); err == nil {
				t.Fatalf("expected rejection for %q", test.key)
			}
		})
	}
	if _, err := ApplyProviderTagPatch(nil, nil, nil); err == nil {
		t.Fatal("nil current map was accepted")
	}
}

func TestPublicationTagKeysForFieldUsesApprovedMappingFootprints(t *testing.T) {
	tests := []struct {
		name  string
		scope librarymetadata.Scope
		field string
		want  []string
	}{
		{"position title", librarymetadata.ScopePosition, "title", []string{"TITLE"}},
		{"release title", librarymetadata.ScopeRelease, "title", []string{"ALBUM"}},
		{"release ASIN", librarymetadata.ScopeRelease, "asin", []string{"ASIN"}},
		{"release script", librarymetadata.ScopeRelease, "script", []string{"SCRIPT"}},
		{"position canonical credit", librarymetadata.ScopePosition, "artist_credit", []string{"ARTIST", "ARTISTS", "MUSICBRAINZ_ARTISTID", "ARTISTSORT", "ARTISTSSORT", "ARTISTS", "MUSICBRAINZ_ARTISTID"}},
		{"release canonical credit", librarymetadata.ScopeRelease, "artist_credit", []string{"ALBUMARTIST", "ALBUMARTISTS", "MUSICBRAINZ_ALBUMARTISTID", "ALBUMARTISTSORT", "ALBUMARTISTSSORT", "ALBUMARTISTS", "MUSICBRAINZ_ALBUMARTISTID"}},
		{"artists only", librarymetadata.ScopePosition, "artists", []string{"ARTISTS"}},
		{"release artist MBID alias", librarymetadata.ScopeRelease, "artist_mbid", []string{"MUSICBRAINZ_ALBUMARTISTID"}},
		{"release sort title", librarymetadata.ScopeRelease, "sort_title", []string{"ALBUMSORT"}},
		{"position sort title", librarymetadata.ScopePosition, "sort_title", []string{"TITLESORT"}},
		{"position musical key", librarymetadata.ScopePosition, "key", []string{"KEY", "INITIALKEY"}},
		{"release album artist sort names unsupported", librarymetadata.ScopeRelease, "album_artist_sort_names", nil},
		{"position movement footprint", librarymetadata.ScopePosition, "movement", []string{"MOVEMENTNAME", "MOVEMENT", "MOVEMENTTOTAL"}},
		{"position work footprint", librarymetadata.ScopePosition, "works", []string{"WORK", "MUSICBRAINZ_WORKID"}},
		{"position contributor footprint", librarymetadata.ScopePosition, "contributors", []string{
			"COMPOSER", "MUSICBRAINZ_COMPOSERID", "LYRICIST", "MUSICBRAINZ_LYRICISTID", "CONDUCTOR", "MUSICBRAINZ_CONDUCTORID",
			"ARRANGER", "MUSICBRAINZ_ARRANGERID", "ENGINEER", "MUSICBRAINZ_ENGINEERID", "PRODUCER", "MUSICBRAINZ_PRODUCERID",
			"REMIXER", "MUSICBRAINZ_REMIXERID", "DJMIXER", "MUSICBRAINZ_DJMIXERID", "MIXER", "MUSICBRAINZ_MIXERID",
			"DIRECTOR", "MUSICBRAINZ_DIRECTORID", "MUSICBRAINZ_PERFORMERID",
		}},
		{"release content advisory footprint", librarymetadata.ScopeRelease, "content_advisory", []string{"ITUNESADVISORY"}},
		{"position content advisory footprint", librarymetadata.ScopePosition, "content_advisory", []string{"ITUNESADVISORY"}},
		{"release artist sort names unsupported", librarymetadata.ScopeRelease, "artist_sort_names", nil},
		{"unsupported registered field", librarymetadata.ScopePosition, "album_artist_credit", nil},
		{"unregistered field", librarymetadata.ScopePosition, "lyrics", nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := PublicationTagKeysForField(test.scope, test.field); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("PublicationTagKeysForField() = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestPublicationTagKeysForContributorValueIncludesOwnedPerformerKeys(t *testing.T) {
	keys, err := PublicationTagKeysForFieldValue(librarymetadata.ScopePosition, "contributors", []librarymetadata.Contributor{
		{Name: "Composer", Role: "composer", Instrument: "ignored for role mapping"},
		{Name: "Guitarist", Role: "performer", Instrument: "guitar"},
		{Name: "Pianist", Role: "performer", Instrument: "piano"},
		{Name: "Vocalist", Role: "performer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"COMPOSER", "MUSICBRAINZ_COMPOSERID", "LYRICIST", "MUSICBRAINZ_LYRICISTID", "CONDUCTOR", "MUSICBRAINZ_CONDUCTORID",
		"ARRANGER", "MUSICBRAINZ_ARRANGERID", "ENGINEER", "MUSICBRAINZ_ENGINEERID", "PRODUCER", "MUSICBRAINZ_PRODUCERID",
		"REMIXER", "MUSICBRAINZ_REMIXERID", "DJMIXER", "MUSICBRAINZ_DJMIXERID", "MIXER", "MUSICBRAINZ_MIXERID",
		"DIRECTOR", "MUSICBRAINZ_DIRECTORID", "MUSICBRAINZ_PERFORMERID",
		"PERFORMER:GUITAR", "MUSICBRAINZ_PERFORMERID:GUITAR", "PERFORMER:PIANO", "MUSICBRAINZ_PERFORMERID:PIANO",
		"PERFORMER:PERFORMER", "MUSICBRAINZ_PERFORMERID:MUSICBRAINZ_PERFORMERID",
	}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("performer-aware contributor footprint = %#v, want %#v", keys, want)
	}
	current := map[string][]string{
		"TITLE": {"Current"}, "PERFORMER:GUITAR": {"Guitarist"},
		"MUSICBRAINZ_PERFORMERID:GUITAR": {"guitar-id"}, "PERFORMER:DRUMS": {"Unrelated performer"},
	}
	protected, err := ApplyProviderTagPatch(current, map[string][]string{"TITLE": {"Provider title"}}, keys)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(protected["PERFORMER:GUITAR"], current["PERFORMER:GUITAR"]) ||
		!reflect.DeepEqual(protected["MUSICBRAINZ_PERFORMERID:GUITAR"], current["MUSICBRAINZ_PERFORMERID:GUITAR"]) ||
		!reflect.DeepEqual(protected["PERFORMER:DRUMS"], current["PERFORMER:DRUMS"]) ||
		!reflect.DeepEqual(protected["TITLE"], []string{"Provider title"}) {
		t.Fatalf("provider projection did not limit its change: got %#v", protected)
	}
	updated, err := ApplyProviderTagPatch(current, map[string][]string{"MUSICBRAINZ_PERFORMERID:DRUMS": {"drums-id"}}, nil)
	if err != nil {
		t.Fatalf("dynamic performer MBID key was rejected: %v", err)
	}
	if !reflect.DeepEqual(updated["MUSICBRAINZ_PERFORMERID:DRUMS"], []string{"drums-id"}) {
		t.Fatalf("dynamic performer MBID key = %#v", updated["MUSICBRAINZ_PERFORMERID:DRUMS"])
	}
}

func TestApplyProviderTagPatchProtectsCompleteOptionalFieldFootprints(t *testing.T) {
	fields := []struct {
		scope librarymetadata.Scope
		name  string
	}{
		{librarymetadata.ScopeRelease, "sort_title"},
		{librarymetadata.ScopePosition, "sort_title"},
		{librarymetadata.ScopeRelease, "artist_credit"},
		{librarymetadata.ScopePosition, "artist_credit"},
		{librarymetadata.ScopePosition, "movement"},
		{librarymetadata.ScopePosition, "works"},
		{librarymetadata.ScopePosition, "contributors"},
		{librarymetadata.ScopePosition, "content_advisory"},
		{librarymetadata.ScopeRelease, "content_advisory"},
	}
	current, patch := make(map[string][]string), make(map[string][]string)
	var protected []string
	for _, field := range fields {
		for _, key := range PublicationTagKeysForField(field.scope, field.name) {
			current[key] = []string{"local:" + key}
			patch[key] = []string{"provider:" + key}
			protected = append(protected, key)
		}
	}
	got, err := ApplyProviderTagPatch(current, patch, protected)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, current) {
		t.Fatalf("protected optional footprint changed: got=%#v want=%#v", got, current)
	}
}
