//go:build integration

package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCatalogEdgeRevisionPopulatedUpgradeAndWriters(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, trackEditionRevisionMigration)

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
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
	exec(`INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method)
		VALUES (?,?,?,'manual')`, provider, providerRelease, release)
	exec(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method)
		VALUES (?,?,?,'manual')`, provider, providerRecording, recording)
	exec(`INSERT INTO provider_local_track(provider_id,provider_track_id,local_track_id,method)
		VALUES (?,?,?,'manual')`, provider, providerTrack, track)

	applyMigrationsThrough(t, db, catalogEdgeRevisionMigration)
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
			FROM catalog_edge_revision`).Scan(ctx, &rows); err != nil {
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
		t.Fatalf("backfilled %d guards; want %d", len(before), len(expected))
	}
	tokens := make(map[int64]bool)
	for _, k := range expected {
		g := before[k]
		if g.Revision <= 0 || tokens[g.Revision] || g.Revision != g.BaseRevision {
			t.Fatalf("invalid backfill for %v: %+v", k, g)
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

	variant := uuid.New()
	exec(`INSERT INTO media_variant(id,size_bytes) VALUES (?,1)`, variant)
	exec(`INSERT INTO track_source(id,track_id,media_variant_id,decision_method) VALUES (?,?,?,'manual')`, uuid.New(), track, variant)
	exec(`UPDATE track_source SET selected=true WHERE track_id=?`, track)
	exec(`UPDATE release_track SET medium=1, position=2, metadata='{"test":true}' WHERE id=?`, position)
	exec(`UPDATE provider_local_track SET local_track_id=local_track_id, method='automatic',policy_version='1'`)
	exec(`UPDATE provider_local_recording SET method='automatic',policy_version='1'`)
	exec(`UPDATE provider_local_release SET method='automatic',policy_version='1'`)
	exec(`UPDATE provider_release_track SET release_id=release_id, position=1, metadata='{"test":true}' WHERE id=?`, providerTrack)
	assertChanged()

	exec(`UPDATE release_track SET release_id=?, medium=0 WHERE id=?`, otherRelease, position)
	assertChanged(edition, otherEdition)
	exec(`UPDATE release_track SET recording_id=CASE WHEN id=? THEN ?::uuid ELSE ?::uuid END WHERE id IN (?,?)`,
		position, otherRecording, recording, position, otherPosition)
	assertChanged(pos, otherPos)
	exec(`UPDATE provider_local_release SET provider_release_id=?,local_release_id=?`, otherProviderRelease, otherRelease)
	assertChanged(pr, otherPR)
	exec(`UPDATE provider_local_recording SET provider_recording_id=?,local_recording_id=?`, otherProviderRecording, otherRecording)
	assertChanged(prec, otherPRec, rec, otherRec)
	exec(`UPDATE provider_local_track SET provider_track_id=?,local_track_id=?`, otherProviderTrack, otherTrack)
	assertChanged(pt, otherPT, tr, otherTR)
	// ON UPDATE CASCADE changes the binding witness, not the binding edge.
	exec(`UPDATE provider_release_track SET release_id=?,recording_id=? WHERE id=?`,
		providerRelease, providerRecording, otherProviderTrack)
	assertChanged(otherPT)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM provider_local_track`, nil},
		{`INSERT INTO provider_local_track(provider_id,provider_track_id,local_track_id,method) VALUES (?,?,?,'manual')`,
			[]any{provider, otherProviderTrack, otherTrack}},
		{`INSERT INTO release_track(release_id,track_id,position,recording_id) VALUES (?,?,3,?),(?,?,4,?)`,
			[]any{otherRelease, track, recording, otherRelease, track, recording}},
	} {
		if _, err := tx.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("%s: %v", stmt.sql, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertChanged(otherPT, otherTR, otherEdition, pos)
	exec(`DELETE FROM release_track WHERE release_id=? AND position=3`, otherRelease)
	assertChanged(otherEdition, pos)

	newRecording := uuid.New()
	exec(`WITH recording AS (INSERT INTO local_recording(id) VALUES (?) RETURNING id)
		INSERT INTO release_track(release_id,track_id,position,recording_id)
		SELECT ?,?,5,id FROM recording`, newRecording, otherRelease, otherTrack)
	provisioned := read()
	newPos, newRec := key{"recording_positions", newRecording}, key{"recording_binding", newRecording}
	if g := provisioned[newPos]; g.BaseRevision <= 0 || g.Revision <= g.BaseRevision {
		t.Fatalf("same-statement position insert did not advance new guard: %+v", g)
	}
	if g := provisioned[newRec]; g.Revision <= 0 || g.Revision != g.BaseRevision {
		t.Fatalf("new recording has invalid binding guard: %+v", g)
	}
	before = provisioned

	// Retiring a local track must not interfere with its FK cascade to
	// track_source or track_edition_revision.
	exec(`UPDATE release_track SET track_id=? WHERE track_id=?`, otherTrack, track)
	assertChanged(otherEdition)
	exec(`DELETE FROM local_track WHERE id=?`, track)
	var sources int
	if err := db.NewRaw(`SELECT count(*) FROM track_source WHERE track_id=?`, track).Scan(ctx, &sources); err != nil || sources != 0 {
		t.Fatalf("cascaded sources = %d, %v; want 0", sources, err)
	}
	if _, exists := read()[tr]; exists {
		t.Fatal("deleted track left a guard")
	}
	exec(`INSERT INTO local_track(id) VALUES (?)`, track)
	if got := read()[tr]; got.Revision <= before[tr].Revision || got.BaseRevision != got.Revision {
		t.Fatalf("recreated owner reused old guard: before %+v, after %+v", before[tr], got)
	}
	_, err = db.ExecContext(ctx, `SELECT public.advance_catalog_edge_revision('track_binding', ?, ?)`, track, before[tr].Revision)
	assertTrackEditionSQLState(t, err, "40001")

	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("rollback populated catalog edge revision: %v", err)
	}
	assertMigrationGroup(t, group, []string{catalogEdgeRevisionMigration}, "rolled back")
	for _, relation := range []string{"catalog_edge_revision", "catalog_edge_revision_seq"} {
		if relationName(t, db, relation) != nil {
			t.Errorf("%s remains after rollback", relation)
		}
	}
	// Existing graphs and their binding constraints survive rollback.
	exec(`UPDATE provider_local_track SET local_track_id=? WHERE provider_track_id=?`, track, otherProviderTrack)
	var bindings int
	if err := db.NewRaw(`SELECT count(*) FROM provider_local_track
		WHERE provider_track_id=? AND binding_release_id=? AND local_track_id=?`,
		otherProviderTrack, providerRelease, track).Scan(ctx, &bindings); err != nil || bindings != 1 {
		t.Fatalf("retained bindings = %d, %v; want 1", bindings, err)
	}
}
