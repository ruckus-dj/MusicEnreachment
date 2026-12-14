//go:build integration

package persistence

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLibraryMusicBrainzIssuesRequireCanonicalBindingsPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	cache := NewProviderCacheRepository(db)
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "issue-test", Endpoint: "https://example.invalid", ConfigurationIdentity: "current"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity)
	artistID, badArtistID := uuid.New(), uuid.New()
	recordingID, badRecordingID, unboundRecordingID := uuid.New(), uuid.New(), uuid.New()
	releaseID, trackA, trackB, trackC, trackD := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	positionA, positionB, positionC, positionD := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	artistMBID, recordingMBID, target := uuid.New(), uuid.New(), uuid.New()
	providerArtist, badProviderArtist, providerRecording, badProviderRecording := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'Artist'),(?,'Invalid artist')`, artistID, badArtistID)
	exec(`INSERT INTO local_release(id,title) VALUES (?,'Album')`, releaseID)
	exec(`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Artist','')`, releaseID, artistID)
	exec(`INSERT INTO local_recording(id,title) VALUES (?,'Recording'),(?,'Invalid'),(?,'Unbound')`, recordingID, badRecordingID, unboundRecordingID)
	exec(`INSERT INTO local_track(id,title) VALUES (?,'A'),(?,'B'),(?,'C'),(?,'D')`, trackA, trackB, trackC, trackD)
	exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position,displayed_number) VALUES
		(?,?,?,?,0,0,'1'),(?,?,?,?,0,1,'2'),(?,?,?,?,0,2,'3'),(?,?,?,?,0,3,'4') RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`,
		positionA, releaseID, trackA, recordingID, positionB, releaseID, trackB, recordingID,
		positionC, releaseID, trackC, badRecordingID, positionD, releaseID, trackD, unboundRecordingID)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Artist'),(?,?,?,'Invalid')`,
		providerArtist, provider.ID, strings.ToUpper(artistMBID.String()), badProviderArtist, provider.ID, strings.ReplaceAll(artistMBID.String(), "-", ""))
	exec(testpostgres.ManualBindingSQL("artist", 2),
		provider.ID, providerArtist, artistID, provider.ID, badProviderArtist, badArtistID)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Recording'),(?,?,?,'Invalid')`,
		providerRecording, provider.ID, strings.ToUpper(recordingMBID.String()), badProviderRecording, provider.ID, strings.ReplaceAll(recordingMBID.String(), "-", ""))
	exec(testpostgres.ManualBindingSQL("recording", 2),
		provider.ID, providerRecording, recordingID, provider.ID, badProviderRecording, badRecordingID)
	observed := time.Now().UTC().Truncate(time.Microsecond)
	exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
		VALUES (?,?,'artist',?,'not_found',NULL,?,1,1),(?,?,'recording',?,'replacement_pending',?,?,1,1)`,
		source.ID, source.ConfigurationIdentity, artistMBID, observed,
		source.ID, source.ConfigurationIdentity, recordingMBID, target, observed)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Browsing must neither create observations nor alter the canonical bindings.
	snapshot := func() [5]int {
		t.Helper()
		var counts [5]int
		err := db.NewRaw(`SELECT (SELECT count(*) FROM musicbrainz_lookup_issue),
			(SELECT count(*) FROM provider_local_artist), (SELECT count(*) FROM provider_local_recording),
			(SELECT count(*) FROM provider_source_entity), (SELECT count(*) FROM provider_response_cache)`).
			Scan(ctx, &counts[0], &counts[1], &counts[2], &counts[3], &counts[4])
		if err != nil {
			t.Fatal(err)
		}
		return counts
	}
	before := snapshot()
	repo := NewLibraryRepository(db)
	check := func(active bool) {
		t.Helper()
		artist, err := repo.ReadLibraryArtistDetails(ctx, artistID)
		if err != nil {
			t.Fatal(err)
		}
		badArtist, err := repo.ReadLibraryArtistDetails(ctx, badArtistID)
		if err != nil || badArtist.MusicBrainzIssue != nil {
			t.Fatalf("invalid artist binding: %+v, %v", badArtist, err)
		}
		checkIssue := func(label string, issue *MusicBrainzLookupIssue, status, replacement string, want bool) {
			t.Helper()
			if !want {
				if issue != nil {
					t.Fatalf("%s unexpected issue: %+v", label, issue)
				}
				return
			}
			if issue == nil || issue.Status != status || issue.ReplacementMBID != replacement || !issue.ObservedAt.Equal(observed) {
				t.Fatalf("%s issue: %+v", label, issue)
			}
		}
		checkIssue("artist", artist.MusicBrainzIssue, MusicBrainzLookupNotFound, "", active)
		for _, id := range []uuid.UUID{recordingID, badRecordingID, unboundRecordingID} {
			display, err := repo.ReadMetadataDisplay(ctx, librarymetadata.ScopeRecording, releaseID, id)
			if err != nil {
				t.Fatal(err)
			}
			checkIssue("recording metadata", display.MusicBrainzIssue, MusicBrainzLookupReplacementPending, target.String(), active && id == recordingID)
			if id == recordingID && len(display.ProviderRecordingLinks) != 1 {
				t.Fatalf("recording binding disappeared: %+v", display.ProviderRecordingLinks)
			}
		}
		detail, err := repo.ReadReleaseDetail(ctx, releaseID)
		if err != nil || detail == nil {
			t.Fatalf("release detail: %+v, %v", detail, err)
		}
		seen := map[uuid.UUID]bool{}
		for _, track := range detail.Tracks {
			seen[track.ID] = true
			checkIssue("release position", track.RecordingMusicBrainzIssue, MusicBrainzLookupReplacementPending, target.String(),
				active && (track.ID == positionA || track.ID == positionB))
			if (track.ID == positionA || track.ID == positionB) && len(track.RecordingProviderLinks) != 1 {
				t.Fatalf("position binding disappeared: %+v", track)
			}
		}
		for _, id := range []uuid.UUID{positionA, positionB, positionC, positionD} {
			if !seen[id] {
				t.Fatalf("missing position %s", id)
			}
		}
	}
	check(true)
	if got := snapshot(); got != before {
		t.Fatalf("browsing wrote storage: before %v after %v", before, got)
	}
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value='changed' WHERE setting_name='musicbrainz_config_identity'`); err != nil {
		t.Fatal(err)
	}
	check(false)
	if got := snapshot(); got != before {
		t.Fatalf("stale browsing wrote storage: before %v after %v", before, got)
	}
}
