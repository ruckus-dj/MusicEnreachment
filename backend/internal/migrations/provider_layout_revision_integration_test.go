//go:build integration

package migrations_test

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestProviderLayoutRevisionPopulatedUpgradeAndWriters(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, catalogEdgeRevisionMigration)

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	type key struct {
		Scope   string
		OwnerID uuid.UUID
	}
	type guard struct {
		Scope        string
		OwnerID      uuid.UUID
		Revision     int64
		BaseRevision int64
	}
	read := func() map[key]guard {
		t.Helper()
		var rows []guard
		if err := db.NewRaw(`SELECT scope, owner_id, revision, base_revision FROM catalog_edge_revision`).Scan(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		result := make(map[key]guard, len(rows))
		for _, row := range rows {
			result[key{row.Scope, row.OwnerID}] = row
		}
		return result
	}
	provider, otherProvider := uuid.New(), uuid.New()
	release, otherRelease := key{"release_layout", uuid.New()}, key{"release_layout", uuid.New()}
	recording, otherRecording := key{"recording_layout", uuid.New()}, key{"recording_layout", uuid.New()}
	track, otherTrack := key{"track_layout", uuid.New()}, key{"track_layout", uuid.New()}
	source, otherSource := uuid.New(), uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz'),(?,'other')`, provider, otherProvider)
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'one'),(?,?,?,'two')`,
		release.OwnerID, provider, uuid.NewString(), otherRelease.OwnerID, provider, uuid.NewString())
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'one'),(?,?,?,'two')`,
		recording.OwnerID, provider, uuid.NewString(), otherRecording.OwnerID, provider, uuid.NewString())
	insertTrack := func(track, release, recording key) {
		t.Helper()
		exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
			VALUES (?,?,?,?,0,0,'1')`, track.OwnerID, provider, release.OwnerID, recording.OwnerID)
	}
	insertTrack(track, release, recording)
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'one','',''),(?,?,'two','','')`, source, provider, otherSource, provider)
	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,
		medium,position,displayed_number,authority,fetch_order) VALUES (?,?,?,?,?,0,0,'1',1,1)`,
		source, provider, track.OwnerID, release.OwnerID, recording.OwnerID)

	oldGuards := read()
	applyMigrationsThrough(t, db, providerLayoutRevisionMigration)
	before := read()
	expected := []key{release, otherRelease, recording, otherRecording, track}
	if len(before) != len(oldGuards)+len(expected) {
		t.Fatalf("backfilled %d guards; want %d", len(before)-len(oldGuards), len(expected))
	}
	for _, k := range expected {
		if g := before[k]; g.Revision <= 0 || g.Revision != g.BaseRevision {
			t.Fatalf("invalid backfill for %v: %+v", k, g)
		}
	}
	for k, g := range oldGuards {
		if before[k] != g {
			t.Errorf("existing guard %v changed during backfill: before %+v, after %+v", k, g, before[k])
		}
	}

	assertChanged := func(changed ...key) {
		t.Helper()
		after := read()
		for _, k := range changed {
			if after[k].Revision <= before[k].Revision || after[k].BaseRevision != before[k].Revision {
				t.Errorf("guard %v: before %+v, after %+v", k, before[k], after[k])
			}
			delete(before, k)
		}
		unchanged := maps.Clone(after)
		for _, k := range changed {
			delete(unchanged, k)
		}
		if !maps.Equal(before, unchanged) {
			t.Errorf("unaffected guards changed: before %+v, after %+v", before, unchanged)
		}
		before = after
	}

	exec(`UPDATE provider_release SET metadata='{"test":true}',provider_key=provider_key`)
	exec(`UPDATE provider_recording SET metadata='{"test":true}',provider_id=provider_id`)
	exec(`UPDATE provider_release_track SET metadata=metadata,present=present`)
	exec(`UPDATE provider_source_release_track SET provider_source_id=provider_source_id,present=present`)
	assertChanged()
	exec(`UPDATE provider_release SET provider_key=? WHERE id=?`, uuid.NewString(), release.OwnerID)
	assertChanged(release)
	exec(`UPDATE provider_recording SET provider_key=? WHERE id=?`, uuid.NewString(), recording.OwnerID)
	assertChanged(recording)
	exec(`UPDATE provider_release SET provider_id=? WHERE id=?`, otherProvider, otherRelease.OwnerID)
	assertChanged(otherRelease)
	exec(`UPDATE provider_recording SET provider_id=? WHERE id=?`, otherProvider, otherRecording.OwnerID)
	assertChanged(otherRecording)
	exec(`UPDATE provider_release SET provider_id=? WHERE id=?`, provider, otherRelease.OwnerID)
	assertChanged(otherRelease)
	exec(`UPDATE provider_recording SET provider_id=? WHERE id=?`, provider, otherRecording.OwnerID)
	assertChanged(otherRecording)
	exec(`UPDATE provider_release_track SET medium=1,position=1,metadata='{"test":true}' WHERE id=?`, track.OwnerID)
	assertChanged(release, recording, track)
	exec(`UPDATE provider_release_track SET present=false,medium=NULL,position=NULL WHERE id=?`, track.OwnerID)
	assertChanged(release, recording, track)

	// A registry insert creates the track guard without advancing it.
	insertTrack(otherTrack, otherRelease, otherRecording)
	inserted := read()
	if g := inserted[otherTrack]; g.Revision <= 0 || g.Revision != g.BaseRevision {
		t.Fatalf("registry insert did not only provision the track guard: %+v", g)
	}
	before[otherTrack] = inserted[otherTrack]
	binding := key{"provider_track", otherTrack.OwnerID}
	before[binding] = inserted[binding]
	assertChanged(otherRelease, otherRecording)

	exec(`UPDATE provider_source_release_track SET provider_source_id=?,present=false WHERE track_id=?`, otherSource, track.OwnerID)
	assertChanged(release, recording, track)
	exec(`UPDATE provider_source_release_track SET track_id=?,release_id=?,recording_id=?,present=true WHERE track_id=?`,
		otherTrack.OwnerID, otherRelease.OwnerID, otherRecording.OwnerID, track.OwnerID)
	assertChanged(release, otherRelease, recording, otherRecording, track, otherTrack)
	exec(`DELETE FROM provider_source WHERE id=?`, otherSource)
	assertChanged(otherRelease, otherRecording, otherTrack)

	// Registry rekeying retires the old track guards. If the track layout
	// trigger runs before its owner trigger, the new guard cannot advance.
	rekeyed := key{"track_layout", uuid.New()}
	exec(`UPDATE provider_release_track SET id=?,release_id=?,recording_id=?,medium=2,position=2 WHERE id=?`,
		rekeyed.OwnerID, release.OwnerID, recording.OwnerID, otherTrack.OwnerID)
	rekeyedRows := read()
	if g := rekeyedRows[rekeyed]; g.BaseRevision <= inserted[otherTrack].Revision || g.Revision <= g.BaseRevision {
		t.Fatalf("rekeyed track guard was not provisioned and advanced: %+v", g)
	}
	delete(before, otherTrack)
	delete(before, binding)
	before[rekeyed] = rekeyedRows[rekeyed]
	newBinding := key{"provider_track", rekeyed.OwnerID}
	before[newBinding] = rekeyedRows[newBinding]
	assertChanged(release, otherRelease, recording, otherRecording)
	exec(`DELETE FROM provider_release_track WHERE id=?`, rekeyed.OwnerID)
	delete(before, rekeyed)
	delete(before, newBinding)
	assertChanged(release, recording)

	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,
		medium,position,displayed_number,authority,fetch_order) VALUES (?,?,?,?,?,0,0,'1',1,1)`,
		source, provider, track.OwnerID, release.OwnerID, recording.OwnerID)
	assertChanged(release, recording, track)
	assertProviderLayoutRejectsStaleWriter(t, db, track.OwnerID)

	wantAfterRollback := read()
	for _, k := range expected {
		delete(wantAfterRollback, k)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{providerLayoutRevisionMigration}, "rolled back")
	if got := read(); !maps.Equal(got, wantAfterRollback) {
		t.Fatalf("guards after rollback = %+v, want %+v", got, wantAfterRollback)
	}
	exec(`UPDATE provider_source_release_track SET position=3 WHERE track_id=?`, track.OwnerID)
	exec(`UPDATE provider_release_track SET release_id=?,recording_id=? WHERE id=?`, otherRelease.OwnerID, otherRecording.OwnerID, track.OwnerID)
	trackBinding := key{"provider_track", track.OwnerID}
	if got := read()[trackBinding]; got.Revision <= wantAfterRollback[trackBinding].Revision {
		t.Fatalf("binding trigger did not survive rollback: %+v", got)
	}
}

func assertProviderLayoutRejectsStaleWriter(t *testing.T, db *bun.DB, track uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	var pid int
	if err := writer.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	// Registry and source writes affect different rows but share reverse
	// layout guards. The source writer must not adopt newly committed guards.
	if _, err := writer.ExecContext(ctx, `UPDATE provider_release_track SET metadata='{"concurrent":true}' WHERE id=?`, track); err != nil {
		t.Fatal(err)
	}
	const update = `UPDATE provider_source_release_track SET position=2 WHERE track_id=?`
	result := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx, update, track)
		result <- err
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := db.NewRaw(`SELECT EXISTS (
			SELECT FROM pg_stat_activity WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))
		)`, pid).Scan(ctx, &waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("expected source writer to wait, got %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		assertTrackEditionSQLState(t, err, "40001")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var position int
	if err := db.NewRaw(`SELECT position FROM provider_source_release_track WHERE track_id=?`, track).Scan(ctx, &position); err != nil || position != 0 {
		t.Fatalf("source position after stale write = %d, %v; want 0", position, err)
	}
	if _, err := db.ExecContext(ctx, update, track); err != nil {
		t.Fatalf("fresh retry failed: %v", err)
	}
}
