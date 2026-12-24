//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// TestMatchingManualConfirmationPreservesPositionStructurePostgreSQL proves
// that a confirmed MusicBrainz match passes accepted release metadata
// through both the library graph and the publication snapshot.
func TestMatchingManualConfirmationPreservesPositionStructurePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixture := newIncomingMatchFixture(t, ctx, db, func(raw json.RawMessage) json.RawMessage {
		response := strings.NewReplacer(
			`"title":"Fixture Album",`, `"title":"Fixture Album","date":"2014-09-10","country":"XW","status":"Official","barcode":"1234567890123",`+
				`"release-group":{"id":"aa000000-bbbb-4ccc-8ddd-eeeeeeeeeeee","primary-type":"Album","secondary-types":["Live"],"first-release-date":"2014-05"},`,
			`"position":1,"track-count"`, `"position":1,"title":"Disc A","format":"CD","track-count"`,
			`"number":"1","recording"`, `"number":"07","length":123000,"recording"`,
			`"name":"Fixture Artist"}}`, `"name":"Fixture Artist","sort-name":"Artist, Fixture"}}`,
		)
		return json.RawMessage(response.Replace(string(raw)))
	})
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','custom'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatalf("configure exact provider source for publication: %v", err)
	}

	// Recording credits and ISRCs require an accepted direct lookup.
	cache := persistence.NewProviderCacheRepository(db)
	acceptFixtureRecording(t, cache, fixture.source, "Fixture Track")
	fence := fixture.evaluation(nil).Provider
	current, err := cache.GetMusicBrainzMatchingSnapshot(ctx, fence.Endpoint, fence.ConfigurationIdentity, fixture.releaseKeys,
		[]string{"release-lookup:" + fixture.releaseKeys[0], "release-lookup:" + fixture.releaseKeys[1]})
	if err != nil {
		t.Fatal(err)
	}
	fixture.acceptedProjectionRev = current.AcceptedProjectionRevision
	confirm := manualMatchConfirmation(t, db, fixture, "07")
	if err := confirm(); err != nil {
		t.Fatalf("confirm manual match: %v", err)
	}

	var displayedNumber, mediumTitle, mediumFormat string
	var releaseID, positionID uuid.UUID
	var durationMS *int64
	if err := db.NewRaw(`SELECT position.release_id,position.id,position.displayed_number,position.duration_ms,medium.title,medium.format
		FROM release_track position
		JOIN provider_local_release mapping ON mapping.local_release_id=position.release_id AND mapping.provider_id=?
		JOIN release_medium medium ON medium.release_id=position.release_id AND medium.medium=position.medium
		WHERE mapping.provider_release_id=? ORDER BY position.position`,
		fixture.provider, fixture.releaseID).Scan(ctx, &releaseID, &positionID, &displayedNumber, &durationMS, &mediumTitle, &mediumFormat); err != nil {
		t.Fatalf("read materialized position structure: %v", err)
	}
	if displayedNumber != "07" {
		t.Fatalf("displayed_number=%q, want exact provider value 07", displayedNumber)
	}
	if durationMS == nil || *durationMS != 123000 {
		t.Fatalf("duration_ms=%v, want exact position track length 123000", durationMS)
	}
	if mediumTitle != "Disc A" || mediumFormat != "CD" {
		t.Fatalf("medium title/format=%q/%q, want accepted media values", mediumTitle, mediumFormat)
	}
	// The Local edition has a conflicting date and a catalog number absent from MusicBrainz.
	localRelease, localRecording, localTrack := uuid.New(), uuid.New(), uuid.New()
	var trackID uuid.UUID
	if err := db.NewRaw("SELECT track_id FROM release_track WHERE id=?", positionID).Scan(ctx, &trackID); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO provider_release(id,provider_id,provider_key,title,metadata)
 VALUES (?,?,?,'Local edition','{"edition":{"release_date":"1990","catalog_number":"LOCAL-ONLY"}}')`, []any{localRelease, catalogdb.LocalProviderID, fixture.releaseKeys[0]}},
		{`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Local recording')`, []any{localRecording, catalogdb.LocalProviderID, uuid.NewString()}},
		{`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
 SELECT ?,?,?,?,medium,position,displayed_number FROM release_track WHERE id=?`, []any{localTrack, catalogdb.LocalProviderID, localRelease, localRecording, positionID}},
		{testpostgres.ManualBindingSQL("release", 1), []any{catalogdb.LocalProviderID, localRelease, releaseID}},
		{testpostgres.ManualBindingSQL("track", 1), []any{catalogdb.LocalProviderID, localTrack, trackID}},
	} {
		if _, err := db.ExecContext(ctx, row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := persistence.NewSetupManagerRepository(db).ReadLibraryFirstPublicationContext(ctx, releaseID, positionID)
	if err != nil {
		t.Fatalf("read publication context: %v", err)
	}
	projection, err := publication.ProjectTags(snapshot.Tags)
	if err != nil {
		t.Fatalf("project new publication tags: %v, release=%+v position=%+v", err, snapshot.Tags.Release, snapshot.Tags.Position)
	}
	if got := projection.Tags["CATALOGNUMBER"]; len(got) != 0 {
		t.Errorf("Local catalog number leaked into MusicBrainz tags: %q", got)
	}
	for key, want := range map[string][]string{
		"TRACKNUMBER": {"1"}, "TRACKTOTAL": {"1"}, "DISCNUMBER": {"1"}, "DISCTOTAL": {"1"},
		"DISCSUBTITLE": {"Disc A"}, "MEDIA": {"CD"}, "RELEASEDATE": {"2014-09-10"}, "ORIGINALDATE": {"2014-05"},
		"RELEASETYPE": {"Album"}, "RELEASETYPES": {"Live"}, "RELEASECOUNTRY": {"XW"}, "RELEASESTATUS": {"Official"},
		"BARCODE": {"1234567890123"}, "ISRC": {"USABC2400001"}, "ALBUMARTISTSORT": {"Fixture Artist"},
		"MUSICBRAINZ_ALBUMID": {"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}, "MUSICBRAINZ_RELEASEGROUPID": {"aa000000-bbbb-4ccc-8ddd-eeeeeeeeeeee"},
		"MUSICBRAINZ_TRACKID": {"dddddddd-dddd-4ddd-8ddd-dddddddddddd"}, "MUSICBRAINZ_RELEASETRACKID": {"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"},
	} {
		if got := projection.Tags[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	for key, want := range map[string]string{"TRACK_NUMBER": "1", "ALBUM_YEAR": "2014", "ALBUM_TYPE": "Album - Live", "ALBUM_MBID_PART": "aaaaaaaa"} {
		if got := snapshot.TemplateTokens[key]; got != want {
			t.Errorf("path token %s = %q, want %q", key, got, want)
		}
	}
	template, err := publication.ParseTemplate(`{TRACK_NUMBER:02}`)
	if err != nil {
		t.Fatal(err)
	}
	path, err := template.Render(func(key string) publication.TokenValue {
		value, ok := snapshot.TemplateTokens[key]
		return publication.TokenValue{Value: value, Present: ok}
	})
	if err != nil || !reflect.DeepEqual(path, []string{"01"}) {
		t.Fatalf("formatted track position = %v, %v; want 01 despite printed label 07", path, err)
	}
	library := persistence.NewLibraryRepository(db)
	edit, err := library.ReadMetadata(ctx, librarymetadata.ScopeRelease, uuid.Nil, releaseID)
	if err != nil {
		t.Fatal(err)
	}
	edit.Envelope.Desired["release_date"] = librarymetadata.FieldValue{State: librarymetadata.StateValue, Value: "2001", Authority: librarymetadata.AuthorityManual, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual}}
	if _, err := library.UpdateMetadata(ctx, librarymetadata.ScopeRelease, uuid.Nil, releaseID, edit.Revision, edit.Envelope, nil); err != nil {
		t.Fatal(err)
	}
	edited, err := persistence.NewSetupManagerRepository(db).ReadLibraryFirstPublicationContext(ctx, releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	tags, err := publication.ProjectTags(edited.Tags)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tags.Tags["RELEASEDATE"], []string{"2001"}) || edited.TemplateTokens["ALBUM_YEAR"] != "2001" || !reflect.DeepEqual(tags.Tags["BARCODE"], []string{"1234567890123"}) || len(tags.Tags["CATALOGNUMBER"]) != 0 {
		t.Fatalf("manual date with two bound editions: tags=%v year=%s", tags.Tags, edited.TemplateTokens["ALBUM_YEAR"])
	}

	// Supply a complete Local credit list, independently of the MB release.
	localArtist := uuid.New()
	var artistID uuid.UUID
	if err := db.NewRaw("SELECT artist_id FROM release_artist WHERE release_id=? ORDER BY position LIMIT 1", releaseID).Scan(ctx, &artistID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Local Artist')", localArtist, catalogdb.LocalProviderID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, testpostgres.ManualBindingSQL("artist", 1), catalogdb.LocalProviderID, localArtist, artistID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO provider_release_artist_credit(provider_id, release_id, position, artist_id,credit_name) VALUES (?,?,0,?,'Local Album Artist')", catalogdb.LocalProviderID, localRelease, localArtist); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_recording SET metadata=jsonb_build_object('credits',jsonb_build_array(jsonb_build_object('artist_id',?::uuid,'credit_name','Local Track Artist'))) WHERE id=?`, localArtist, localRecording); err != nil {
		t.Fatal(err)
	}
	// A track pin overrides the album edition, but keeps the manual field.
	settings := persistence.NewSetupManagerRepository(db)
	if err := settings.SetMetadataEdition(ctx, releaseID, uuid.Nil, fixture.releaseID); err != nil {
		t.Fatal(err)
	}
	if err := settings.SetMetadataEdition(ctx, releaseID, positionID, localRelease); err != nil {
		t.Fatal(err)
	}
	pinned, err := settings.ReadLibraryFirstPublicationContext(ctx, releaseID, positionID)
	if err != nil {
		t.Fatal(err)
	}
	localTags, err := publication.ProjectTags(pinned.Tags)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(localTags.Tags["ALBUM"], []string{"Local edition"}) || !reflect.DeepEqual(localTags.Tags["TITLE"], []string{"Local recording"}) ||
		!reflect.DeepEqual(localTags.Tags["ALBUMARTIST"], []string{"Local Album Artist"}) || !reflect.DeepEqual(localTags.Tags["ARTIST"], []string{"Local Track Artist"}) ||
		len(localTags.Tags["MUSICBRAINZ_ALBUMID"]) != 0 || len(localTags.Tags["MUSICBRAINZ_ARTISTID"]) != 0 ||
		!reflect.DeepEqual(localTags.Tags["RELEASEDATE"], []string{"2001"}) || pinned.TemplateTokens["ALBUM_YEAR"] != "2001" ||
		!reflect.DeepEqual(localTags.Tags["CATALOGNUMBER"], []string{"LOCAL-ONLY"}) || len(localTags.Tags["BARCODE"]) != 0 {
		t.Fatalf("manual date with Local track pin: tags=%v year=%s", localTags.Tags, pinned.TemplateTokens["ALBUM_YEAR"])
	}
}
