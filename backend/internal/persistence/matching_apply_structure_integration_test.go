//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// TestApplyCurrentMatchingEvaluationPreservesPositionStructurePostgreSQL proves
// that a new automatic MusicBrainz match passes accepted release metadata
// through both the library graph and the publication snapshot.
func TestApplyCurrentMatchingEvaluationPreservesPositionStructurePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixture := newIncomingMatchFixture(t, ctx, db, func(raw json.RawMessage) json.RawMessage {
		response := strings.NewReplacer(
			`"title":"Fixture Album",`, `"title":"Fixture Album","date":"2014-09-10","country":"XW","status":"Official","barcode":"1234567890123",`+
				`"release-group":{"id":"aa000000-bbbb-4ccc-8ddd-eeeeeeeeeeee","primary-type":"Album","secondary-types":["Live"],"first-release-date":"2014-05"},`,
			`"position":1,"track-count"`, `"position":1,"title":"Disc A","format":"CD","track-count"`,
			`"number":"1","recording"`, `"number":"07","length":123000,"recording"`,
			`"length":201000,`, `"length":201000,"isrcs":["USABC2400001"],`,
			`"name":"Fixture Artist"}}`, `"name":"Fixture Artist","sort-name":"Artist, Fixture"}}`,
		)
		return json.RawMessage(response.Replace(string(raw)))
	})
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','custom'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatalf("configure exact provider source for publication: %v", err)
	}

	repository := persistence.NewIncomingMatchCandidateRepository(db)
	evaluation := fixture.evaluation([]persistence.IncomingMatchCandidate{
		fixture.candidate(fixture.memberA, .95), fixture.candidate(fixture.memberB, .95),
	})
	evaluation.Groups[0].Evidence = matchingApplyEvidence(t, fixture, fixture.trackID)
	if err := repository.Replace(ctx, evaluation); err != nil {
		t.Fatalf("persist unique matching evaluation: %v", err)
	}
	header, _ := mustIncomingMatchResult(t, ctx, repository, fixture.group.ID)

	if err := repository.ApplyCurrentMatchingEvaluation(ctx, fixture.group.ID, header.EvaluationRevision); err != nil {
		t.Fatalf("apply matching evaluation: %v", err)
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
	snapshot, err := persistence.NewSetupManagerRepository(db).ReadLibraryFirstPublicationContext(ctx, releaseID, positionID)
	if err != nil {
		t.Fatalf("read publication context: %v", err)
	}
	projection, err := publication.ProjectTags(snapshot.Tags)
	if err != nil {
		t.Fatalf("project new publication tags: %v", err)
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
}
