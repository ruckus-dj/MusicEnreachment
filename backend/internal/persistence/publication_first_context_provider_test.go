package persistence

import (
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func firstPublicationProviderTestContext(releaseDesired, positionDesired map[string]librarymetadata.FieldValue) *LibraryFirstPublicationContext {
	if releaseDesired == nil {
		releaseDesired = map[string]librarymetadata.FieldValue{}
	}
	if positionDesired == nil {
		positionDesired = map[string]librarymetadata.FieldValue{}
	}
	clone := func(desired map[string]librarymetadata.FieldValue) map[string]librarymetadata.FieldValue {
		result := make(map[string]librarymetadata.FieldValue, len(desired))
		for name, value := range desired {
			result[name] = value
		}
		return result
	}
	release := librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopeRelease, Desired: clone(releaseDesired)}
	position := librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition, Desired: clone(positionDesired)}
	releaseProjection := librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopeRelease, Desired: clone(releaseDesired)}
	positionProjection := librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition, Desired: clone(positionDesired)}
	credits := []librarymetadata.ArtistCredit{{ArtistName: "Artist", CreditName: "Artist"}}
	return &LibraryFirstPublicationContext{
		Metadata: FirstPublicationMetadata{
			Release:   LibraryMetadata{Envelope: release},
			Track:     LibraryMetadata{Envelope: librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopeTrack, Desired: map[string]librarymetadata.FieldValue{}}},
			Position:  LibraryMetadata{Envelope: position},
			Recording: LibraryMetadata{Envelope: librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopeRecording, Desired: map[string]librarymetadata.FieldValue{}}},
		},
		Tags: publication.TagProjectionInput{
			Release: publication.ReleaseTags{
				Title: "Album", Artist: credits, ArtistCreditsResolved: true, ArtistCreditTerminal: true, Desired: &releaseProjection,
			},
			Position: publication.PositionTags{
				Title: "Track", Artist: credits, ArtistCreditsResolved: true, ArtistCreditTerminal: true, Desired: &positionProjection,
			},
		},
		TemplateTokens:         map[string]string{"ALBUM_NAME": "Album", "TRACK_NAME": "Track", "TRACK_NUMBER": ""},
		ResolvedOptionalFields: map[string]librarymetadata.ResolvedField{},
	}
}

func firstPublicationProviderValue(name, source string, value any) librarymetadata.FieldValue {
	return librarymetadata.FieldValue{
		State: librarymetadata.StateValue, Value: value, Authority: librarymetadata.AuthorityAutomatic,
		Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider, SourceField: source},
	}
}

func TestApplyFirstPublicationProviderFactsProjectsDatesTypesIdentitiesMediumAndTotals(t *testing.T) {
	releaseID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	if firstPublicationProviderUUID(uuid.Nil.String()) != nil {
		t.Fatal("zero MBID became a first publication identity")
	}
	groupID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	recordingID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	releaseTrackID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	trackTotal, discTotal := 15, 2
	result := firstPublicationProviderTestContext(nil, nil)
	result.providerFacts = &firstPublicationProviderFacts{
		ReleaseFields: map[string]librarymetadata.FieldValue{
			"release_date":            firstPublicationProviderValue("release_date", "date", "2014-09-10"),
			"original_release_date":   firstPublicationProviderValue("original_release_date", "release-group.first-release-date", "2013"),
			"release_primary_type":    firstPublicationProviderValue("release_primary_type", "release-group.primary-type", "Album"),
			"release_secondary_types": firstPublicationProviderValue("release_secondary_types", "release-group.secondary-types", []string{"Remix", "Live"}),
			"release_country":         firstPublicationProviderValue("release_country", "country", "XW"),
			"label":                   firstPublicationProviderValue("label", "label-info", []string{"Label A", "Label A"}),
		},
		PositionFields: map[string]librarymetadata.FieldValue{
			"disc_title": firstPublicationProviderValue("disc_title", "media.title", "Disc One"),
		},
		ReleaseID:      &releaseID,
		ReleaseGroupID: &groupID,
		RecordingID:    &recordingID,
		ReleaseTrackID: &releaseTrackID,
		TrackNumber:    firstPublicationIntPointerForTest(7),
		TrackTotal:     &trackTotal,
		DiscTotal:      &discTotal,
		CatalogNumbers: []string{"CAT-1", "CAT-2"},
	}
	applyFirstPublicationProviderFacts(result)
	applyFirstPublicationPathTokens(result)

	if result.Tags.Release.ID == nil || *result.Tags.Release.ID != releaseID ||
		result.Tags.Release.GroupID == nil || *result.Tags.Release.GroupID != groupID ||
		result.Tags.Position.RecordingID == nil || *result.Tags.Position.RecordingID != recordingID ||
		result.Tags.Position.ReleaseTrackID == nil || *result.Tags.Position.ReleaseTrackID != releaseTrackID {
		t.Fatalf("provider identities = %+v", result.Tags)
	}
	if result.Tags.Position.TrackNumber == nil || *result.Tags.Position.TrackNumber != 7 ||
		result.Tags.Position.TrackTotal == nil || *result.Tags.Position.TrackTotal != 15 ||
		result.Tags.Position.DiscTotal == nil || *result.Tags.Position.DiscTotal != 2 {
		t.Fatalf("provider numbering = %+v", result.Tags.Position)
	}
	if got := result.TemplateTokens["ALBUM_YEAR"]; got != "2014" {
		t.Fatalf("ALBUM_YEAR = %q", got)
	}
	if got := result.TemplateTokens["ALBUM_TYPE"]; got != "Album - Remix - Live" {
		t.Fatalf("ALBUM_TYPE = %q", got)
	}
	if got := result.TemplateTokens["ALBUM_PRIMARY_TYPE"]; got != "Album" {
		t.Fatalf("ALBUM_PRIMARY_TYPE = %q", got)
	}
	if got := result.TemplateTokens["TRACK_NUMBER"]; got != "7" {
		t.Fatalf("TRACK_NUMBER = %q", got)
	}

	projection, err := publication.ProjectTags(result.Tags)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string][]string{
		"RELEASEDATE":                {"2014-09-10"},
		"ORIGINALDATE":               {"2013"},
		"RELEASETYPE":                {"Album"},
		"RELEASETYPES":               {"Remix", "Live"},
		"RELEASECOUNTRY":             {"XW"},
		"LABEL":                      {"Label A", "Label A"},
		"CATALOGNUMBER":              {"CAT-1", "CAT-2"},
		"DISCSUBTITLE":               {"Disc One"},
		"MUSICBRAINZ_ALBUMID":        {releaseID.String()},
		"MUSICBRAINZ_RELEASEGROUPID": {groupID.String()},
		"MUSICBRAINZ_TRACKID":        {recordingID.String()},
		"MUSICBRAINZ_RELEASETRACKID": {releaseTrackID.String()},
		"TRACKNUMBER":                {"7"},
		"TRACKTOTAL":                 {"15"},
		"DISCTOTAL":                  {"2"},
	} {
		if got := projection.Tags[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, want %#v", key, got, want)
		}
	}
}

func TestApplyFirstPublicationProviderFactsPreservesManualValuesAndExplicitClears(t *testing.T) {
	releaseDesired := map[string]librarymetadata.FieldValue{
		"release_date":         {State: librarymetadata.StateValue, Value: "2001", Authority: librarymetadata.AuthorityManual, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual}},
		"release_primary_type": {State: librarymetadata.StateExplicitEmpty, Authority: librarymetadata.AuthorityManual, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual}},
		"release_mbid":         {State: librarymetadata.StateAbsent, Authority: librarymetadata.AuthorityManual, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual}},
		"catalog_number":       {State: librarymetadata.StateValue, Value: "LOCAL-CAT", Authority: librarymetadata.AuthorityManual, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual}},
	}
	result := firstPublicationProviderTestContext(releaseDesired, nil)
	if err := resolveFirstPublicationOptionalFields(result); err != nil {
		t.Fatal(err)
	}
	providerID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	result.providerFacts = &firstPublicationProviderFacts{
		ReleaseFields: map[string]librarymetadata.FieldValue{
			"release_date":         firstPublicationProviderValue("release_date", "date", "1999"),
			"release_primary_type": firstPublicationProviderValue("release_primary_type", "release-group.primary-type", "Album"),
			"barcode":              firstPublicationProviderValue("barcode", "barcode", "012345"),
		},
		ReleaseID:      &providerID,
		CatalogNumbers: []string{"PROVIDER-1", "PROVIDER-2"},
	}
	applyFirstPublicationProviderFacts(result)
	applyFirstPublicationPathTokens(result)

	if got := result.Tags.Release.Desired.Desired["release_date"].Value; got != "2001" {
		t.Fatalf("manual release date = %#v", got)
	}
	if got := result.TemplateTokens["ALBUM_YEAR"]; got != "2001" {
		t.Fatalf("manual ALBUM_YEAR = %q", got)
	}
	if field, exists := result.Tags.Release.Desired.Desired["release_primary_type"]; !exists || field.State != librarymetadata.StateExplicitEmpty {
		t.Fatalf("provider primary type replaced an explicit local clear: %#v", field)
	}
	if _, exists := result.TemplateTokens["ALBUM_TYPE"]; exists {
		t.Fatal("path type was invented after an explicit local clear")
	}
	if result.Tags.Release.ID != nil {
		t.Fatal("provider identity replaced an explicit local absence")
	}
	if got := result.Tags.Release.Desired.Desired["barcode"].Value; got != "012345" {
		t.Fatalf("provider barcode fallback = %#v", got)
	}
	if got := result.Tags.Release.Desired.Desired["catalog_number"].Value; got != "LOCAL-CAT" {
		t.Fatalf("manual catalog number = %#v", got)
	}
	if len(result.Tags.Release.CatalogNumbers) != 0 {
		t.Fatalf("provider catalog list overrode a manual value: %#v", result.Tags.Release.CatalogNumbers)
	}

	for _, path := range []*string{nil, new("future.flac")} {
		projection := identityProjection(result, map[string][]string{"RELEASEDATE": {"2001"}}, path)
		if !projection.valid(path != nil) || projection.RelativePath != path ||
			!reflect.DeepEqual(projection.Tags["RELEASETYPE"], []string{}) ||
			!reflect.DeepEqual(projection.Tags["RELEASEDATE"], []string{"2001"}) {
			t.Fatalf("identity projection lost clear or manual value: %+v", projection)
		}
		if path == nil && projection.valid(true) {
			t.Fatal("published projection without a path")
		}
		projection.RelativePath = new("../other.flac")
		if projection.valid(true) {
			t.Fatal("projection escaped output root")
		}
		projection.RelativePath = path
		projection.Tags["RELEASETYPE"] = nil
		if projection.valid(path != nil) {
			t.Fatal("null tag values treated as explicit clears")
		}
	}

	template, err := publication.ParseTemplate(`{TRACK_NUMBER:02 | "unknown"}.{EXT}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		override librarymetadata.FieldValue
		position *int
		want     string
		tag      []string
	}{
		{name: "pregap", position: firstPublicationIntPointer(0), want: "0", tag: []string{"0"}},
		{name: "manual value", override: librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: 12}, position: firstPublicationIntPointer(0), want: "12", tag: []string{"12"}},
		{name: "manual clear", override: librarymetadata.FieldValue{State: librarymetadata.StateExplicitEmpty}, position: firstPublicationIntPointer(3), tag: []string{}},
		{name: "absent override", override: librarymetadata.FieldValue{State: librarymetadata.StateAbsent}, position: firstPublicationIntPointer(3), want: "3", tag: []string{"3"}},
		{name: "unknown position"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desired := map[string]librarymetadata.FieldValue{}
			if tc.override.State != "" {
				tc.override.Authority = librarymetadata.AuthorityManual
				tc.override.Provenance.Kind = librarymetadata.ProvenanceManual
				desired["track_number"] = tc.override
			}
			result := firstPublicationProviderTestContext(nil, desired)
			result.providerFacts = &firstPublicationProviderFacts{TrackNumber: tc.position}
			applyFirstPublicationProviderFacts(result)
			applyFirstPublicationPathTokens(result)
			if got, present := result.TemplateTokens["TRACK_NUMBER"]; got != tc.want || present != (tc.want != "") {
				t.Fatalf("TRACK_NUMBER = %q, present = %t", got, present)
			}
			components, err := template.Render(func(key string) publication.TokenValue {
				if key == "EXT" {
					return publication.TokenValue{Value: "flac", Present: true}
				}
				value, present := result.TemplateTokens[key]
				return publication.TokenValue{Value: value, Present: present}
			})
			if err != nil {
				t.Fatal(err)
			}
			wantPath := tc.want
			switch len(wantPath) {
			case 0:
				wantPath = "unknown"
			case 1:
				wantPath = "0" + wantPath
			}
			if want := []string{wantPath + ".flac"}; !reflect.DeepEqual(components, want) {
				t.Fatalf("rendered path = %v, want %v", components, want)
			}
			projection, err := publication.ProjectTags(result.Tags)
			if err != nil {
				t.Fatal(err)
			}
			if got := projection.Tags["TRACKNUMBER"]; !reflect.DeepEqual(got, tc.tag) {
				t.Fatalf("TRACKNUMBER = %#v, want %#v", got, tc.tag)
			}
		})
	}
}

func TestApplyFirstPublicationProviderFactsKeepsProviderRecordingFieldsPositionScoped(t *testing.T) {
	result := firstPublicationProviderTestContext(nil, nil)
	result.providerFacts = &firstPublicationProviderFacts{
		PositionFields: map[string]librarymetadata.FieldValue{
			"isrc": firstPublicationProviderValue("isrc", "isrcs", []any{"USAAA0000001"}),
			"works": firstPublicationProviderValue("works", "relations", []any{
				map[string]any{"name": "Work", "mbid": "55555555-5555-4555-8555-555555555555"},
			}),
			"contributors": firstPublicationProviderValue("contributors", "relations", []any{
				map[string]any{"name": "Composer", "role": "composer", "mbid": "66666666-6666-4666-8666-666666666666"},
			}),
		},
	}
	applyFirstPublicationProviderFacts(result)
	projection, err := publication.ProjectTags(result.Tags)
	if err != nil {
		t.Fatal(err)
	}
	if got := projection.Tags["ISRC"]; !reflect.DeepEqual(got, []string{"USAAA0000001"}) {
		t.Fatalf("ISRC = %#v", got)
	}
	if got := projection.Tags["WORK"]; !reflect.DeepEqual(got, []string{"Work"}) {
		t.Fatalf("WORK = %#v", got)
	}
	if got := projection.Tags["COMPOSER"]; !reflect.DeepEqual(got, []string{"Composer"}) {
		t.Fatalf("COMPOSER = %#v", got)
	}
	if _, exists := result.Tags.Release.Desired.Desired["isrc"]; exists {
		t.Fatal("position-scoped recording field leaked into the release envelope")
	}
}

func TestFirstPublicationAlbumTypeUsesCombinedPrimaryAndSecondaryTypes(t *testing.T) {
	for _, test := range []struct {
		name      string
		primary   string
		secondary []string
		want      string
	}{
		{name: "album with secondary", primary: "Album", secondary: []string{"Remix"}, want: "Album - Remix"},
		{name: "ep", primary: "EP", want: "EP"},
		{name: "single", primary: "Single", want: "Single"},
		{name: "live ep", primary: "EP", secondary: []string{"Live"}, want: "EP"},
		{name: "remix single", primary: "Single", secondary: []string{"Remix"}, want: "Single"},
		{name: "secondary only", secondary: []string{"Compilation", "Live"}, want: "Compilation - Live"},
		{name: "empty", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := firstPublicationAlbumType(test.primary, test.secondary); got != test.want {
				t.Fatalf("firstPublicationAlbumType(%q, %#v) = %q, want %q", test.primary, test.secondary, got, test.want)
			}
		})
	}
}

func firstPublicationIntPointerForTest(value int) *int { return &value }
