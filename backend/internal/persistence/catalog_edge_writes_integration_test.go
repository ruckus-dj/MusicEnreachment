//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingRejectsUnlinkedOwnersBeforeCommit(t *testing.T) {
	t.Parallel()
	fixture := testpostgres.OpenMigrated(t)
	db := testpostgres.CheckOptimisticSQL(t, fixture)
	ctx := t.Context()
	for _, owner := range []string{"release", "recording"} {
		id := uuid.New()
		table := "local_" + owner
		err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(id,title) VALUES (?,'Unlinked')`, id); err != nil {
				return err
			}
			if owner == "release" {
				return requireMatchingReleaseArtist(ctx, tx, id)
			}
			return requireMatchingRecordingPositions(ctx, tx, []uuid.UUID{id})
		})
		if !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("unlinked %s: %v", owner, err)
		}
		var leaked bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id=?)`, id).Scan(ctx, &leaked); err != nil || leaked {
			t.Fatalf("unlinked %s retained=%v, err=%v", owner, leaked, err)
		}
	}

	// A check of the committed edges must not write either parent. In
	// particular, the former deferred SET id=id would wait for this edit.
	release, recording := uuid.New(), uuid.New()
	insertTrackEditionReleases(t, fixture, release)
	if _, err := fixture.ExecContext(ctx, `WITH medium AS (
			INSERT INTO release_medium(release_id,medium) VALUES (?,0) RETURNING release_id
		), track AS (INSERT INTO local_track(id) VALUES (?) RETURNING id),
		rec AS (INSERT INTO local_recording(id) VALUES (?) RETURNING id)
		INSERT INTO release_track(id,release_id,track_id,position,recording_id)
		SELECT ?,medium.release_id,track.id,1,rec.id FROM medium,track,rec`,
		release, uuid.New(), recording, uuid.New()); err != nil {
		t.Fatal(err)
	}
	edit, err := fixture.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = edit.Rollback() }()
	for table, id := range map[string]uuid.UUID{"local_release": release, "local_recording": recording} {
		if _, err := edit.ExecContext(ctx, `UPDATE `+table+` SET title='Edited' WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
	}
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := db.RunInTx(check, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := requireMatchingReleaseArtist(ctx, tx, release); err != nil {
			return err
		}
		return requireMatchingRecordingPositions(ctx, tx, []uuid.UUID{recording})
	}); err != nil {
		t.Fatal(err)
	}
	if err := edit.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogEdgeRevisionWriters(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	write := func(mutation catalogEdgeMutation, query string, args ...any) {
		t.Helper()
		if err := writeCatalogEdgesForTest(ctx, db, mutation, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	move := func(kind, extraSet string, provider, entity, owner uuid.UUID) {
		t.Helper()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := bindingidentity.ProvisionEntity(ctx, tx, kind, provider, entity); err != nil {
				return err
			}
			_, err := writeCatalogBinding(ctx, tx, kind, bindingidentity.MoveProvisionedSQL(kind, extraSet, "true"), entity, owner)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	provider := uuid.New()
	release, otherRelease, track, otherTrack := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	recording, otherRecording, position, otherPosition := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	providerRelease, otherProviderRelease := uuid.New(), uuid.New()
	providerRecording, otherProviderRecording := uuid.New(), uuid.New()
	providerTrack, otherProviderTrack := uuid.New(), uuid.New()
	insertTrackEditionReleases(t, db, release, otherRelease)
	exec(`INSERT INTO release_medium(release_id,medium) VALUES (?,0),(?,1),(?,0)`, release, release, otherRelease)
	exec(`INSERT INTO local_track(id) VALUES (?),(?)`, track, otherTrack)
	exec(`WITH recordings AS (INSERT INTO local_recording(id) VALUES (?),(?) RETURNING id)
		INSERT INTO release_track(id,release_id,track_id,position,recording_id)
		SELECT ?::uuid,?::uuid,?::uuid,1,id FROM recordings WHERE id=?
		UNION ALL SELECT ?::uuid,?::uuid,?::uuid,1,id FROM recordings WHERE id=?`,
		recording, otherRecording, position, release, track, recording, otherPosition, otherRelease, otherTrack, otherRecording)
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'one'),(?,?,?,'two')`,
		providerRelease, provider, uuid.NewString(), otherProviderRelease, provider, uuid.NewString())
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'one'),(?,?,?,'two')`,
		providerRecording, provider, uuid.NewString(), otherProviderRecording, provider, uuid.NewString())
	insertProviderTrack := func(id, parent, rec uuid.UUID) {
		t.Helper()
		exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
			VALUES (?,?,?,?,0,0,'1')`, id, provider, parent, rec)
	}
	insertProviderTrack(providerTrack, providerRelease, providerRecording)
	insertProviderTrack(otherProviderTrack, otherProviderRelease, otherProviderRecording)
	exec(testpostgres.ManualBindingSQL("release", 1), provider, providerRelease, release)
	exec(testpostgres.ManualBindingSQL("recording", 1), provider, providerRecording, recording)
	exec(testpostgres.ManualBindingSQL("track", 1), provider, providerTrack, track)
	testpostgres.SeedCatalogRevisions(t, db)
	type key struct {
		scope string
		id    uuid.UUID
	}
	type guard struct {
		Scope        string
		OwnerID      uuid.UUID
		Revision     int64
		BaseRevision int64
		LastWriter   string
	}
	read := func() map[key]guard {
		t.Helper()
		var rows []guard
		if err := db.NewRaw(`SELECT scope, owner_id, revision, base_revision, last_writer::text
			FROM catalog_edge_revision WHERE scope NOT IN ('track_layout','release_layout','recording_layout')`).Scan(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		result := make(map[key]guard, len(rows))
		for _, row := range rows {
			result[key{row.Scope, row.OwnerID}] = row
		}
		return result
	}
	edition, otherEdition := key{"edition", release}, key{"edition", otherRelease}
	rec, otherRec := key{"recording_binding", recording}, key{"recording_binding", otherRecording}
	pos, otherPos := key{"recording_positions", recording}, key{"recording_positions", otherRecording}
	pr, otherPR := key{"provider_release", providerRelease}, key{"provider_release", otherProviderRelease}
	prec, otherPRec := key{"provider_recording", providerRecording}, key{"provider_recording", otherProviderRecording}
	pt, otherPT := key{"provider_track", providerTrack}, key{"provider_track", otherProviderTrack}
	tr, otherTR := key{"track_binding", track}, key{"track_binding", otherTrack}
	expected := []key{edition, otherEdition, rec, otherRec, pos, otherPos, pr, otherPR, prec, otherPRec, pt, otherPT, tr, otherTR}
	before := read()
	if len(before) != len(expected) {
		t.Fatalf("initialized %d guards; want %d", len(before), len(expected))
	}
	tokens := make(map[int64]bool)
	for _, k := range expected {
		g := before[k]
		if g.Revision <= 0 || tokens[g.Revision] {
			t.Fatalf("invalid initialization for %v: %+v", k, g)
		}
		tokens[g.Revision] = true
	}
	assertChanged := func(changed ...key) {
		t.Helper()
		after := read()
		if len(after) != len(before) {
			t.Fatalf("guard count = %d, want %d", len(after), len(before))
		}
		didChange := make(map[key]bool, len(changed))
		for _, k := range changed {
			didChange[k] = true
			if after[k].Revision <= before[k].Revision || after[k].BaseRevision != before[k].Revision || after[k].LastWriter == before[k].LastWriter {
				t.Errorf("guard %v: before %+v, after %+v", k, before[k], after[k])
			}
		}
		for k, g := range before {
			if !didChange[k] && after[k] != g {
				t.Errorf("unaffected guard %v changed: before %+v, after %+v", k, g, after[k])
			}
		}
		before = after
	}

	variant := domain.MediaVariantID{1}
	exec(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,1,now(),'sha256')`, variant)
	exec(`INSERT INTO track_source(id,track_id,media_variant_id,decision_method) VALUES (?,?,?,'manual')`, uuid.New(), track, variant)
	exec(`UPDATE track_source SET selected=true WHERE track_id=?`, track)
	write(releasePositionMutation, `UPDATE release_track SET medium=1, position=2, metadata='{"test":true}' WHERE id=?`, position)
	write(bindingEdgeMutation("track"), `UPDATE provider_local_track SET local_track_id=local_track_id, method='automatic',decision_origin='matching'`)
	write(bindingEdgeMutation("recording"), `UPDATE provider_local_recording SET method='automatic',decision_origin='matching'`)
	write(bindingEdgeMutation("release"), `UPDATE provider_local_release SET method='automatic',decision_origin='matching'`)
	write(providerTrackMutation, `UPDATE provider_release_track SET release_id=release_id, position=1, metadata='{"test":true}' WHERE id=?`, providerTrack)
	assertChanged()

	write(releasePositionMutation, `UPDATE release_track SET release_id=?, medium=0 WHERE id=?`, otherRelease, position)
	assertChanged(edition, otherEdition)
	write(releasePositionMutation, `UPDATE release_track SET recording_id=CASE WHEN id=? THEN ?::uuid ELSE ?::uuid END WHERE id IN (?,?)`,
		position, otherRecording, recording, position, otherPosition)
	assertChanged(pos, otherPos)
	move("release", ",local_release_id=?", provider, otherProviderRelease, otherRelease)
	assertChanged(pr, otherPR)
	move("recording", ",local_recording_id=?", provider, otherProviderRecording, otherRecording)
	assertChanged(prec, otherPRec, rec, otherRec)
	move("track", ",local_track_id=?", provider, otherProviderTrack, otherTrack)
	assertChanged(pt, otherPT, tr, otherTR)
	// Retargeting the recording invalidates the track binding's proof even
	// when the binding row itself is unchanged.
	write(providerTrackMutation, `UPDATE provider_release_track SET recording_id=? WHERE id=?`,
		providerRecording, otherProviderTrack)
	assertChanged(otherPT)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []struct {
		mutation catalogEdgeMutation
		sql      string
		args     []any
	}{
		{bindingEdgeMutation("track"), `DELETE FROM provider_local_track`, nil},
		{bindingEdgeMutation("track"), bindingidentity.InsertProvisionedSQL("track", `VALUES (?::uuid,?::uuid,?::uuid,'manual',NULL)`, ""),
			[]any{provider, otherProviderTrack, otherTrack}},
		{releasePositionMutation, `INSERT INTO release_track(release_id,track_id,position,recording_id) VALUES (?,?,3,?),(?,?,4,?)`,
			[]any{otherRelease, track, recording, otherRelease, track, recording}},
	} {
		if _, err := writeCatalogEdges(ctx, tx, stmt.mutation, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("%s: %v", stmt.sql, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertChanged(otherPT, otherTR, otherEdition, pos)
	write(releasePositionMutation, `DELETE FROM release_track WHERE release_id=? AND position=3`, otherRelease)
	assertChanged(otherEdition, pos)

	newRecording := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := insertLocalCatalogOwner(ctx, tx, "local_recording", newRecording, `INSERT INTO local_recording(id) VALUES (?)`, newRecording); err != nil {
			return err
		}
		_, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `INSERT INTO release_track(release_id,track_id,position,recording_id)
			VALUES (?,?,5,?)`, otherRelease, otherTrack, newRecording)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	provisioned := read()
	newPos, newRec := key{"recording_positions", newRecording}, key{"recording_binding", newRecording}
	if g := provisioned[newPos]; g.BaseRevision <= 0 || g.Revision <= g.BaseRevision {
		t.Fatalf("same-transaction position insert did not advance new guard: %+v", g)
	}
	if g := provisioned[newRec]; g.Revision <= 0 {
		t.Fatalf("new recording has invalid binding guard: %+v", g)
	}
	before = provisioned

	// Retiring a local track must not interfere with its FK cascade to
	// track_source or track_edition_revision.
	write(releasePositionMutation, `UPDATE release_track SET track_id=? WHERE track_id=?`, otherTrack, track)
	assertChanged(otherEdition)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := deleteLocalCatalogOwners(ctx, tx, "local_track", `DELETE FROM local_track WHERE id=?`, track)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var sources int
	if err := db.NewRaw(`SELECT count(*) FROM track_source WHERE track_id=?`, track).Scan(ctx, &sources); err != nil || sources != 0 {
		t.Fatalf("cascaded sources = %d, %v; want 0", sources, err)
	}
	if _, exists := read()[tr]; exists {
		t.Fatal("deleted track left a guard")
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return insertLocalCatalogOwner(ctx, tx, "local_track", track, `INSERT INTO local_track(id) VALUES (?)`, track)
	}); err != nil {
		t.Fatal(err)
	}
	if got := read()[tr]; got.Revision <= before[tr].Revision || got.BaseRevision != got.Revision {
		t.Fatalf("recreated owner reused old guard: before %+v, after %+v", before[tr], got)
	}
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return advanceCatalogEdgeRevisions(ctx, tx, []catalogEdgeObservation{{Scope: "track_binding", OwnerID: track, Revision: before[tr].Revision}})
	})
	if !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("recreated owner accepted old revision: %v", err)
	}

}

func writeCatalogEdgesForTest(ctx context.Context, db *bun.DB, mutation catalogEdgeMutation, statement string, args ...any) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := writeCatalogEdges(ctx, tx, mutation, statement, args...)
		return err
	})
}
