//go:build integration

package persistence_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestStandaloneReleaseRequiresReachableCatalogPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	id := uuid.New()
	request := persistence.LibraryReleaseCreateRequest{ReleaseID: &id, Title: "Local release"}
	if _, err := repository.CreateStandaloneRelease(ctx, request); err == nil || !strings.Contains(err.Error(), "at least one artist credit") {
		t.Fatalf("release without artist credit: %v", err)
	}
	request.NewArtists = []persistence.LibraryReleaseCreateArtist{{Key: "artist", Name: "Local artist"}}
	request.Credits = []persistence.LibraryReleaseCreateCredit{{
		ArtistRef: persistence.LibraryReleaseCreateArtistRef{Kind: "new", Key: "artist"}, CreditName: "Local artist",
	}}
	request.NewRecordings = []persistence.LibraryReleaseCreateRecording{{Key: "recording", Title: "Local recording"}}
	if _, err := repository.CreateStandaloneRelease(ctx, request); err == nil || !strings.Contains(err.Error(), "unreferenced new recording") {
		t.Fatalf("release with unreferenced recording: %v", err)
	}
	var exists bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM local_release WHERE id=?) OR EXISTS(SELECT 1 FROM local_recording)`,
		id).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("invalid requests left parents: exists=%t, err=%v", exists, err)
	}

	trackless := request
	trackless.ReleaseID, trackless.NewRecordings = nil, nil
	if _, err := repository.CreateStandaloneRelease(ctx, trackless); err != nil {
		t.Fatalf("release with artist and no positions: %v", err)
	}
	recording := &persistence.LibraryReleaseCreateRecordingRef{Kind: "new", Key: "recording"}
	request.Media = []persistence.LibraryReleaseCreateMedium{{
		Key: "disc", Title: "Disc 1", Format: "CD", Positions: []persistence.LibraryReleaseCreatePosition{
			{Key: "first", Title: "First", RecordingRef: recording},
			{Key: "second", Title: "Second", RecordingRef: recording},
		},
	}}
	if _, err := repository.CreateStandaloneRelease(ctx, request); err != nil {
		t.Fatalf("create parent-first graph with shared recording: %v", err)
	}
	var positions, recordings int
	if err := db.NewRaw(`SELECT count(*), count(DISTINCT r.id) FROM release_track p
		JOIN local_recording r ON r.id=p.recording_id
		JOIN release_medium m USING (release_id,medium)
		JOIN release_artist a USING (release_id)
		WHERE p.release_id=? AND m.title='Disc 1' AND m.format='CD' AND a.name='Local artist'`,
		id).Scan(ctx, &positions, &recordings); err != nil || positions != 2 || recordings != 1 {
		t.Fatalf("created graph: positions=%d, recordings=%d, err=%v", positions, recordings, err)
	}
}
