//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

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
		VALUES (?,?,'recording',?,'Sibling',?::jsonb,'{"__direct_recording_lookup":{"authority":3,"fetch_order":2},"artist-credit":{"authority":3,"fetch_order":2}}','{}',3,true,2),
		       (?,?,'artist',?,'Sibling artist','{}','{}','{}',3,true,2)`,
		source.ID, source.ProviderID, recording.String(), `{"artist-credit":[{"artist":{"id":"`+artist.String()+`"}}]}`,
		source.ID, source.ProviderID, artist.String())

	read := func() (*PublicationProviderTagContext, error) {
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var result *PublicationProviderTagContext
		err := db.RunInTx(readCtx, nil, func(ctx context.Context, tx bun.Tx) error {
			return readPublicationProviderTagContextForPositionTx(ctx, tx, fixture.release, fixture.position, source.Endpoint, source.ConfigurationIdentity, &result)
		})
		return result, err
	}
	baseline, err := read()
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

	// Leave sibling changes uncommitted while reading the selected position.
	blocker, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	if _, err := blocker.ExecContext(ctx, `UPDATE provider_source_entity SET name='in flight'
		WHERE provider_source_id=? AND provider_key IN (?,?)`, source.ID, recording.String(), artist.String()); err != nil {
		t.Fatal(err)
	}
	observed, err := read()
	if err != nil || observed.Digest != baseline.Digest {
		t.Fatalf("read after sibling change = %v, err=%v; want baseline digest %s", observed, err, baseline.Digest)
	}
	if _, err := blocker.ExecContext(ctx, `UPDATE provider_source_entity SET name='new title'
		WHERE provider_source_id=? AND provider_key=?`, source.ID, baseline.Position.RecordingProviderKey); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx, `UPDATE local_release SET title='new release title' WHERE id=?`, fixture.release); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx, `UPDATE release_track SET displayed_number='9' WHERE id=?`, fixture.position); err != nil {
		t.Fatal(err)
	}
	if observed, err := read(); err != nil || observed.Digest != baseline.Digest {
		t.Fatalf("read did not retain the last committed projection: %v", err)
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if observed, err := read(); err != nil || observed.Digest == baseline.Digest ||
		observed.ReleaseOwner.Title != "new release title" || observed.PositionOwner.DisplayedNumber != "9" {
		t.Fatalf("read did not pick up committed projection and local owner changes: %v, err=%v", observed, err)
	}
}

func TestPublicationProviderTagArtistOwnersReadSnapshotWithoutFencingBindings(t *testing.T) {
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
	bind := testpostgres.ManualBindingSQL("artist", 1)
	exec(bind, provider, boundArtist, local)
	entities := []MatchingProjectionEntity{
		{Kind: "artist", ProviderKey: boundArtist.String()},
		{Kind: "artist", ProviderKey: unboundArtist.String()},
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	assertArtist := func(reader bun.Tx, want uuid.UUID) {
		t.Helper()
		facts, err := readPublicationProviderTagArtists(ctx, reader, provider, entities)
		if err != nil || len(facts) != 1 || facts[0].ProviderKey != want.String() {
			t.Fatalf("artist facts = %v, err=%v; want only %v", facts, err, want)
		}
	}
	assertArtist(tx, boundArtist)
	if err := publicationGuardWriteWithTimeout(ctx, db, bind, provider, unboundArtist, otherLocal); err != nil {
		t.Fatalf("attach while snapshot is open: %v", err)
	}
	if err := publicationGuardWriteWithTimeout(ctx, db,
		`DELETE FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, provider, boundArtist); err != nil {
		t.Fatalf("detach while snapshot is open: %v", err)
	}
	assertArtist(tx, boundArtist)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, fresh bun.Tx) error {
		assertArtist(fresh, unboundArtist)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPublicationProjectionRejectsCommittedRefreshDuringRead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := prepareConcurrentFirstProviderRefresh(t)
	db, source := fixture.f.db, fixture.source
	refresh := boundPublicationProviderRefresh(t, ctx, fixture, "New accepted release title")
	hook := &publicationProjectionRefreshHook{refresh: func(ctx context.Context) error {
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return fixture.cache.ApplySuccessfulResponse(writeCtx, refresh)
	}}
	read := func(reader *bun.DB) (*PublicationProviderTagContext, error) {
		var result *PublicationProviderTagContext
		err := reader.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return readPublicationProviderTagContextForPositionTx(ctx, tx, fixture.release, fixture.position,
				source.Endpoint, source.ConfigurationIdentity, &result)
		})
		return result, err
	}
	stale, err := read(db.WithQueryHook(hook))
	if !hook.ran || hook.err != nil {
		t.Fatalf("refresh did not commit during the projection read: ran=%v, error=%v", hook.ran, hook.err)
	}
	if stale != nil || !errors.Is(err, errPublicationProjectionChanged) || !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("racing projection = %v, %v; want an admission conflict", stale, err)
	}
	fresh, err := read(db)
	if err != nil || fresh.Release.Name != "New accepted release title" {
		t.Fatalf("fresh projection did not see the accepted release: %v, %v", fresh, err)
	}
}

type publicationProjectionRefreshHook struct {
	refresh func(context.Context) error
	ran     bool
	err     error
}

func (*publicationProjectionRefreshHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook *publicationProjectionRefreshHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if !hook.ran && event.Err == nil && strings.Contains(event.Query, "e.entity_kind='release' AND e.provider_key IN") {
		hook.ran = true
		hook.err = hook.refresh(ctx)
	}
}
