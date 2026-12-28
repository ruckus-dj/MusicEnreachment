//go:build integration

package persistence_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingSharedBindingReconciliationPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"create binding", "promote binding"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			fixture := newIncomingMatchFixture(t, ctx, db)

			consumers := seedMatchingBindingConsumers(t, db, fixture, mode == "promote binding")
			apply := manualMatchConfirmation(t, db, fixture, "1")
			consumers.requireRollback(t, apply)
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			consumers.requireRequests(t, 1, "manual_confirmation")
			if err := apply(); err != nil {
				t.Fatalf("replay confirmation: %v", err)
			}
			consumers.requireRequests(t, 1, "manual_confirmation")
		})
	}
}

type matchingBindingConsumers struct {
	db             *bun.DB
	fixture        *incomingMatchFixture
	recording      uuid.UUID
	originalMethod string
	affected       []uuid.UUID
	unrelated      uuid.UUID
}

func seedMatchingBindingConsumers(t *testing.T, db *bun.DB, fixture *incomingMatchFixture, promote bool) matchingBindingConsumers {
	t.Helper()
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(query string, args []any, dest ...any) {
		t.Helper()
		if err := db.NewRaw(query, args...).Scan(ctx, dest...); err != nil {
			t.Fatal(err)
		}
	}

	// A second release position shares the recording and credits the
	// same provider artist, but is on a different local track.
	var otherEdition, providerRecording uuid.UUID

	read(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`,
		[]any{fixture.provider, fixture.releaseKeys[1]}, &otherEdition)
	read(`SELECT recording.id
		FROM provider_release_track track JOIN provider_recording recording
			ON recording.provider_id=track.provider_id AND recording.id=track.recording_id
		WHERE track.id=?`, []any{fixture.trackID}, &providerRecording)
	otherRelease, otherTrack, otherPosition := uuid.New(), uuid.New(), uuid.New()
	unrelatedRelease, unrelatedTrack, unrelatedPosition := uuid.New(), uuid.New(), uuid.New()
	recordingRelease, recordingPosition := uuid.New(), uuid.New()
	artistPosition, artistID := uuid.New(), uuid.New()
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'Local credit')`, artistID)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Other edition'),(?,'Recording only'),(?,'Unrelated')`,
			otherRelease, recordingRelease, unrelatedRelease); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name)
			VALUES (?,0,?,'Local credit'),(?,0,?,'Local credit'),(?,0,?,'Local credit')`,
			otherRelease, artistID, recordingRelease, artistID, unrelatedRelease, artistID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO local_track(id,title) VALUES (?,'Other track'),(?,'Unrelated track')`, otherTrack, unrelatedTrack)
	exec(testpostgres.ManualBindingSQL("release", 1), fixture.provider, otherEdition, otherRelease)
	exec(`INSERT INTO provider_source_release_artist_credit
		(provider_source_id,provider_id,release_id,position,artist_id,authority,fetch_order)
		SELECT provider_source_id,provider_id,?,position,artist_id,authority,fetch_order
		FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?`,
		otherEdition, fixture.source, fixture.releaseID)
	if !promote {
		// Each position needs a track from its own bound edition. Only the
		// recording connects the second edition to the matching decision.
		recordingEdition, recordingTrack := uuid.New(), uuid.New()
		exec(`INSERT INTO local_track(id,title) VALUES (?,'Recording only')`, recordingTrack)
		exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Recording only')`,
			recordingEdition, fixture.provider, uuid.NewString())
		exec(testpostgres.ManualBindingSQL("release", 1), fixture.provider, recordingEdition, recordingRelease)
		for _, pair := range []struct{ edition, localTrack uuid.UUID }{
			{otherEdition, otherTrack},
			{recordingEdition, recordingTrack},
		} {
			providerTrack := uuid.New()
			exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
				VALUES (?,?,?,?,0,0,'1')`, providerTrack, fixture.provider, pair.edition, providerRecording)
			exec(testpostgres.ManualBindingSQL("track", 1), fixture.provider, providerTrack, pair.localTrack)
		}
		exec(`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0),(?,?,?,0) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`,
			otherPosition, otherRelease, otherTrack, recordingPosition, recordingRelease, recordingTrack)
	} else {
		// Confirmation promotes the retained automatic binding.
		sharedRecording := uuid.New()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_recording(id,title) VALUES (?,'Shared recording')`, sharedRecording); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,recording_id,position) VALUES (?,?,?,?,0),(?,?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`,
				otherPosition, otherRelease, otherTrack, sharedRecording, recordingPosition, recordingRelease, otherTrack, sharedRecording)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		exec(testpostgres.BindingSQL("recording", `VALUES (?,?,?,'automatic','matching')`), fixture.provider, providerRecording, sharedRecording)
	}
	exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0),(?,?,?,1) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`,
		unrelatedPosition, unrelatedRelease, unrelatedTrack, artistPosition, otherRelease, unrelatedTrack)
	// A mapped provider track from the selected edition can live on
	// another local release without being one of the assigned tracks.
	releasePosition, releaseTrack := uuid.New(), uuid.New()
	unassignedProviderTrack, unassignedRecording := uuid.New(), uuid.New()
	exec(`INSERT INTO local_track(id,title) VALUES (?,'Unassigned track')`, releaseTrack)
	exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,1) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`,
		releasePosition, unrelatedRelease, releaseTrack)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Unassigned recording')`,
		unassignedRecording, fixture.provider, uuid.New())
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		VALUES (?,?,?,?,0,9,'10')`, unassignedProviderTrack, fixture.provider, fixture.releaseID, unassignedRecording)
	exec(testpostgres.ManualBindingSQL("track", 1), fixture.provider, unassignedProviderTrack, releaseTrack)
	testpostgres.SeedCatalogRevisions(t, db)

	originalMethod := ""
	if promote {
		originalMethod = "automatic"
	}
	return matchingBindingConsumers{
		db: db, fixture: fixture, recording: providerRecording, originalMethod: originalMethod,
		affected:  []uuid.UUID{otherPosition, artistPosition, recordingPosition, releasePosition},
		unrelated: unrelatedPosition,
	}
}

func (c matchingBindingConsumers) requireRollback(t *testing.T, apply func() error) {
	t.Helper()
	ctx := t.Context()
	if _, err := c.db.ExecContext(ctx, `CREATE FUNCTION reject_matching_binding_request() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected binding reconciliation failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `CREATE TRIGGER reject_matching_binding_request BEFORE INSERT ON publication_reconciliation_dirty_scope
		FOR EACH ROW WHEN (NEW.scope='binding_change') EXECUTE FUNCTION reject_matching_binding_request()`); err != nil {
		t.Fatal(err)
	}
	if err := apply(); err == nil || !strings.Contains(err.Error(), "injected binding reconciliation failure") {
		t.Fatalf("apply must fail when binding reconciliation fails: %v", err)
	}
	var pending, dirty int
	var method string
	if err := c.db.NewRaw(`SELECT (SELECT count(*) FROM publication_reconciliation_request),
		(SELECT count(*) FROM publication_reconciliation_dirty_scope), COALESCE((
		SELECT method FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=?), '')`,
		c.fixture.provider, c.recording).Scan(ctx, &pending, &dirty, &method); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || dirty != 0 || method != c.originalMethod {
		t.Fatalf("failed apply leaked changes: pending=%d dirty=%d recording method=%q, want 0, 0 and %q", pending, dirty, method, c.originalMethod)
	}
	if _, err := c.db.ExecContext(ctx, `DROP TRIGGER reject_matching_binding_request ON publication_reconciliation_dirty_scope`); err != nil {
		t.Fatal(err)
	}
}

func (c matchingBindingConsumers) requireRequests(t *testing.T, ownCount int, ownScope string) {
	t.Helper()
	ctx := t.Context()
	var own []uuid.UUID
	if err := c.db.NewRaw(`SELECT position.id FROM release_track position JOIN provider_local_release binding
		ON binding.local_release_id=position.release_id WHERE binding.provider_id=? AND binding.provider_release_id=?`,
		c.fixture.provider, c.fixture.releaseID).Scan(ctx, &own); err != nil {
		t.Fatal(err)
	}
	if len(own) != ownCount {
		t.Fatalf("got %d assigned positions, want %d", len(own), ownCount)
	}
	assertRequest := func(position uuid.UUID, wantScope string) {
		t.Helper()
		var generation, scopes int
		var scope string
		if err := c.db.NewRaw(`SELECT r.requested_generation,count(*),min(d.scope)
			FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d
				ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id
			WHERE r.position_id=? GROUP BY r.requested_generation`, position).Scan(ctx, &generation, &scopes, &scope); err != nil {
			t.Fatalf("position %s: %v", position, err)
		}
		if generation != 1 || scopes != 1 || scope != wantScope {
			t.Fatalf("position %s: generation=%d scopes=%d scope=%q, want one %q request", position, generation, scopes, scope, wantScope)
		}
	}
	for _, position := range own {
		assertRequest(position, ownScope)
	}
	for _, position := range c.affected {
		assertRequest(position, "binding_change")
	}
	var unrelatedRequests int
	if err := c.db.NewRaw(`SELECT count(*) FROM publication_reconciliation_request WHERE position_id=?`, c.unrelated).Scan(ctx, &unrelatedRequests); err != nil {
		t.Fatal(err)
	}
	if unrelatedRequests != 0 {
		t.Fatalf("unrelated position received %d reconciliation requests", unrelatedRequests)
	}
}
