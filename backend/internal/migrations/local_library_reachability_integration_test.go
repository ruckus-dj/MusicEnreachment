//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestLocalLibraryReachabilityGuardsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigrated(t)
	artist, release, noTracksRelease := uuid.New(), uuid.New(), uuid.New()
	track, sharedRecording, recordingOnly := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO local_artist(id) VALUES (?)`, []any{artist}},
			{`INSERT INTO local_release(id,title) VALUES (?,'tracked')`, []any{release}},
			{`INSERT INTO local_release(id,title) VALUES (?,'no tracks')`, []any{noTracksRelease}},
			{`INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, []any{release, artist}},
			{`INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, []any{noTracksRelease, artist}},
			{`INSERT INTO local_track(id) VALUES (?)`, []any{track}},
			{`INSERT INTO local_recording(id) VALUES (?),(?)`, []any{sharedRecording, recordingOnly}},
			{`INSERT INTO release_track(release_id,"position",track_id,recording_id) VALUES (?,0,?,?),(?,1,?,?),(?,2,?,?)`, []any{release, track, sharedRecording, release, track, sharedRecording, release, track, recordingOnly}},
		} {
			if _, err := tx.NewRaw(q.sql, q.args...).Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("parent-first graph commit (including zero-track release and shared recording): %v", err)
	}

	assertRejected := func(label, diagnostic, sql string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(sql, args...).Exec(ctx); err == nil || !strings.Contains(err.Error(), diagnostic) {
			t.Fatalf("%s: expected %q, got %v", label, diagnostic, err)
		}
	}
	assertRejected("orphan release", "local release must have at least one release artist", `INSERT INTO local_release(id) VALUES (?)`, uuid.New())
	assertRejected("orphan recording", "local recording must have at least one release track", `INSERT INTO local_recording(id) VALUES (?)`, uuid.New())
	assertRejected("remove final release artist", "local release must have at least one release artist", `DELETE FROM release_artist WHERE release_id=?`, release)
	assertRejected("move only artist edge", "local release must have at least one release artist", `UPDATE release_artist SET release_id=?, position=1 WHERE release_id=?`, noTracksRelease, release)
	assertRejected("remove final recording edge", "local recording must have at least one release track", `DELETE FROM release_track WHERE recording_id=?`, recordingOnly)
	if _, err := db.NewRaw(`DELETE FROM release_track WHERE recording_id=? AND position=0`, sharedRecording).Exec(ctx); err != nil {
		t.Fatalf("removing one of multiple recording edges: %v", err)
	}
	assertRejected("truncate artist links", "cannot truncate release_artist", `TRUNCATE release_artist`)

	// With the recording_positions guard, the second deletion waits during
	// its statement, before the deferred reachability checks run.
	racing := uuid.New()
	raceReleases := []uuid.UUID{uuid.New(), uuid.New()}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_recording(id) VALUES (?)`, racing).Exec(ctx); err != nil {
			return err
		}
		for _, r := range raceReleases {
			trk := uuid.New()
			if _, err := tx.NewRaw(`INSERT INTO local_release(id) VALUES (?)`, r).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, r, artist).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO local_track(id) VALUES (?)`, trk).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO release_track(release_id,"position",track_id,recording_id) VALUES (?,0,?,?)`, r, trk, racing).Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raceCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tx, err := db.BeginTx(raceCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var pid int
	if err := tx.NewRaw(`SELECT pg_backend_pid()`).Scan(raceCtx, &pid); err != nil {
		t.Fatal(err)
	}
	const deleteEdge = `DELETE FROM release_track WHERE recording_id=? AND release_id=?`
	if _, err := tx.ExecContext(raceCtx, deleteEdge, racing, raceReleases[0]); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(raceCtx, deleteEdge, racing, raceReleases[1])
		result <- err
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := db.NewRaw(`SELECT EXISTS (
			SELECT FROM pg_stat_activity WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))
		)`, pid).Scan(raceCtx, &waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("expected second deletion to wait, got %v", err)
		case <-raceCtx.Done():
			t.Fatal(raceCtx.Err())
		case <-ticker.C:
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		assertTrackEditionSQLState(t, err, "40001")
	case <-raceCtx.Done():
		t.Fatal(raceCtx.Err())
	}
	assertRejected("retry of final recording edge deletion", "local recording must have at least one release track", deleteEdge, racing, raceReleases[1])
}
