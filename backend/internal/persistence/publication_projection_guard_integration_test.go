//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationProjectionIgnoresSiblingRecordingAndArtistChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := prepareBoundPublicationProvider(t, preparePublicationResultFixture(t))
	db, source := fixture.f.db, fixture.source
	track, recording, artist := uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Sibling')`, recording, source.ProviderID, recording.String())
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Sibling artist')`, artist, source.ProviderID, artist.String())
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		SELECT ?, provider_id, id, ?, 0, 1, '2' FROM provider_release WHERE provider_id=? AND provider_key=?`,
		track, recording, source.ProviderID, fixture.releaseKey)
	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,medium,position,displayed_number,authority,fetch_order)
		SELECT provider_source_id,provider_id,?,release_id,?,medium,position+1,'2',authority,fetch_order
		FROM provider_source_release_track WHERE provider_source_id=? AND present=true`,
		track, recording, source.ID)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,raw_source,authority,complete,fetch_order)
		VALUES (?,?,'recording',?,'Sibling',?::jsonb,'{}','{}',3,true,2),
		       (?,?,'artist',?,'Sibling artist','{}','{}','{}',3,true,2)`,
		source.ID, source.ProviderID, recording.String(), `{"normalized_artists":["`+artist.String()+`"]}`,
		source.ID, source.ProviderID, artist.String())

	read := func(lockRows bool) (*PublicationProviderTagContext, error) {
		var result *PublicationProviderTagContext
		err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return readPublicationProviderTagContextForPositionTx(ctx, tx, fixture.release, fixture.position, source.Endpoint, source.ConfigurationIdentity, lockRows, &result)
		})
		return result, err
	}
	baseline, err := read(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(baseline.Release.Tracks) != 2 || baseline.Release.Tracks[1].ID != track || baseline.Release.Tracks[1].RecordingTitle != "" {
		t.Fatalf("release must retain sibling layout without live recording facts: %+v", baseline.Release.Tracks)
	}
	for _, projection := range baseline.ArtistEntities {
		if projection.ProviderKey == artist.String() {
			t.Fatal("snapshot includes a sibling-only artist")
		}
	}
	exec(`UPDATE provider_source_entity SET name='Refreshed sibling', fetch_order=fetch_order+1
		WHERE provider_source_id=? AND provider_key IN (?,?)`, source.ID, recording.String(), artist.String())

	// Hold both graph keys and the registry row to exercise each former source
	// of false contention while reading the same selected position.
	blocker, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	if err := lockMusicBrainzGraphKeysMode(ctx, blocker, source.ProviderID, false, false,
		[]string{publicationProjectionKey("recording", recording.String()), publicationProjectionKey("artist", artist.String())}); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx, `SELECT id FROM provider_artist WHERE id=? FOR UPDATE`, artist); err != nil {
		t.Fatal(err)
	}
	guarded, err := read(true)
	if err != nil || guarded.Digest != baseline.Digest {
		t.Fatalf("guarded read after sibling change = %v, err=%v; want baseline digest %s", guarded, err, baseline.Digest)
	}
	if err := lockMusicBrainzGraphKeysMode(ctx, blocker, source.ProviderID, false, false,
		[]string{publicationProjectionKey("recording", baseline.Position.RecordingProviderKey)}); err != nil {
		t.Fatal(err)
	}
	if _, err := read(true); !errors.Is(err, ErrPublicationProjectionBusy) {
		t.Fatalf("read against locked selected recording = %v, want projection busy", err)
	}
}

func TestPublicationProviderTagArtistOwnersShareBoundRowsAndFenceAbsentBinding(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	provider, boundArtist, unboundArtist, local, otherLocal := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Bound'),(?,?,?,'Unbound')`,
		boundArtist, provider, boundArtist.String(), unboundArtist, provider, unboundArtist.String())
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'Bound'),(?,'Unbound')`, local, otherLocal)
	const bind = `INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method) VALUES (?,?,?,'manual')`
	exec(bind, provider, boundArtist, local)
	entities := []MatchingProjectionEntity{
		{Kind: "artist", ProviderKey: boundArtist.String()},
		{Kind: "artist", ProviderKey: unboundArtist.String()},
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if facts, err := readPublicationProviderTagArtists(ctx, tx, provider, entities, true); err != nil || len(facts) != 1 {
		t.Fatalf("guarded artist facts = %v, err=%v; want one bound artist", facts, err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, second bun.Tx) error {
		_, err := readPublicationProviderTagArtists(ctx, second, provider, entities[:1], true)
		return err
	}); err != nil {
		t.Fatalf("concurrent bound artist read was blocked: %v", err)
	}
	assertPublicationLockTimeout(t, publicationGuardWriteWithTimeout(ctx, db, bind, provider, unboundArtist, otherLocal))
	assertPublicationLockTimeout(t, publicationGuardWriteWithTimeout(ctx, db,
		`DELETE FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, provider, boundArtist))
}
