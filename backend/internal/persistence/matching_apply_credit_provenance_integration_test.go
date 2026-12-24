//go:build integration

package persistence_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// Apply may use an embedded normalized recording for position metadata, but
// an unmarked recording projection must not write shared titles or credits.
func TestApplyCurrentMatchingEvaluationKeepsLegacyRecordingScopePositionOwnedPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixture := newIncomingMatchFixture(t, ctx, db, func(raw json.RawMessage) json.RawMessage {
		// Force the position title to come from the embedded recording.
		return bytes.Replace(raw, []byte(`"title":"Fixture Track","number":"1"`), []byte(`"title":"","number":"1"`), 1)
	})
	const releaseKey = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	// Seed a conflicting provider-wide projection without a direct-lookup marker.
	const recordingKey = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	if _, err := db.NewRaw(`INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,raw_source,authority,complete,fetch_order)
		VALUES (?,?,'recording',?,'Unmarked Recording',
		'{"title":"Unmarked Recording","artist-credit":[{"name":"Unmarked Credit","artist":{"id":"ffffffff-ffff-4fff-8fff-ffffffffffff","name":"Canonical Recording Artist"}}]}'::jsonb,
		'{"title":{"authority":3,"fetch_order":1},"artist-credit":{"authority":3,"fetch_order":1},"name":{"authority":3,"fetch_order":1}}'::jsonb,
		'{}'::jsonb,3,false,1)`, fixture.source, fixture.provider, recordingKey).Exec(ctx); err != nil {
		t.Fatalf("seed unmarked recording projection: %v", err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	queryKeys := []string{"release-lookup:" + fixture.releaseKeys[0], "release-lookup:" + fixture.releaseKeys[1]}
	snapshot, err := cache.GetMusicBrainzMatchingSnapshot(ctx, "https://musicbrainz.example/ws/2", "incoming-match-integration",
		fixture.releaseKeys, queryKeys)
	if err != nil {
		t.Fatalf("read matching snapshot: %v", err)
	}
	var selected *catalogdb.MatchingRelease
	for index := range snapshot.Releases {
		if snapshot.Releases[index].ProviderKey == releaseKey {
			selected = &snapshot.Releases[index]
		}
	}
	if selected == nil || len(selected.Tracks) != 1 {
		t.Fatalf("snapshot lacks selected release: %+v", snapshot.Releases)
	}
	if track := selected.Tracks[0]; track.RecordingTitle != "" || track.TrackTitle != "Fixture Track" {
		t.Fatalf("snapshot titles: shared=%q position=%q, want only embedded position title", track.RecordingTitle, track.TrackTitle)
	}
	fixture.acceptedProjectionRev = snapshot.AcceptedProjectionRevision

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

	var recordingTitle, trackTitle string
	if err := db.NewRaw(`SELECT recording.title, local_track.title
		FROM provider_local_track mapping
		JOIN local_track ON local_track.id=mapping.local_track_id
		JOIN release_track ON release_track.track_id=local_track.id
		JOIN provider_local_release release_mapping ON release_mapping.local_release_id=release_track.release_id AND release_mapping.provider_id=mapping.provider_id
		JOIN local_recording recording ON recording.id=release_track.recording_id
		WHERE release_mapping.provider_release_id=? AND mapping.provider_id=? AND mapping.provider_track_id=?`,
		fixture.releaseID, fixture.provider, fixture.trackID).Scan(ctx, &recordingTitle, &trackTitle); err != nil {
		t.Fatalf("read materialized titles: %v", err)
	}
	if recordingTitle != "" {
		t.Fatalf("unmarked recording projection became shared local title %q", recordingTitle)
	}
	if trackTitle != "Fixture Track" {
		t.Fatalf("position title=%q, want embedded recording title", trackTitle)
	}
	var recordingCredits, trackCredits int
	if err := db.NewRaw(`SELECT count(*) FROM recording_artist credit
		JOIN provider_local_recording mapping ON mapping.local_recording_id=credit.recording_id
		WHERE mapping.provider_id=? AND mapping.provider_recording_id=(
			SELECT recording_id FROM provider_release_track WHERE provider_id=? AND id=?)`,
		fixture.provider, fixture.provider, fixture.trackID).Scan(ctx, &recordingCredits); err != nil {
		t.Fatalf("count shared recording credits: %v", err)
	}
	var trackCredit string
	if err := db.NewRaw(`SELECT count(*), COALESCE(min(credit.name), '') FROM track_artist credit
		JOIN provider_local_track mapping ON mapping.local_track_id=credit.track_id
		WHERE mapping.provider_id=? AND mapping.provider_track_id=?`,
		fixture.provider, fixture.trackID).Scan(ctx, &trackCredits, &trackCredit); err != nil {
		t.Fatalf("read position credits: %v", err)
	}
	if recordingCredits != 0 {
		t.Fatalf("unmarked recording projection wrote %d shared credits", recordingCredits)
	}
	if trackCredits != 1 || trackCredit != "Recording Credit" {
		t.Fatalf("position credits=%d, name=%q, want only the embedded recording credit", trackCredits, trackCredit)
	}
}
