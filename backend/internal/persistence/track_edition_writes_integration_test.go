//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestTrackEditionRevisionConstraints(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()

	// The first guard sorts before the second so a missing second guard
	// exercises rollback of an already advanced first guard.
	first := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	second := uuid.MustParse("10000000-0000-0000-0000-000000000002")
	unrelated := uuid.New()
	release, edition, recording := uuid.New(), uuid.New(), uuid.New()
	position, otherPosition := uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	write := func(query string, args ...any) {
		t.Helper()
		if err := writeReleasePositionForTest(ctx, db, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO local_track(id,title) VALUES (?,'first'),(?,'second')`, first, second)
	insertTrackEditionReleases(t, db, release, edition)
	exec(`INSERT INTO release_medium(release_id,medium) VALUES (?,0),(?,1),(?,1)`, release, release, edition)
	exec(`INSERT INTO local_recording(id) VALUES (?)`, recording)
	exec(`INSERT INTO local_track(id,title) VALUES (?,'unrelated')`, unrelated)
	testpostgres.SeedCatalogRevisions(t, db)
	write(`INSERT INTO release_track(id,release_id,track_id,position,recording_id)
		VALUES (?,?,?,1,?)`, position, release, first, recording)
	assertTrackEditionRevision(t, db, first, 2)
	assertTrackEditionRevision(t, db, second, 1)
	write(`INSERT INTO release_track(release_id,track_id,position) VALUES (?,?,99)`, release, unrelated)
	assertTrackEditionRevision(t, db, unrelated, 2)

	write(`UPDATE release_track SET position=position, recording_id=recording_id, metadata='{"test":true}',
		metadata_revision=2, displayed_number='1a', duration_ms=10 WHERE id=?`, position)
	exec(`UPDATE local_track SET metadata_revision=metadata_revision+1 WHERE id=?`, first)
	variant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	exec(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256')`, variant)
	exec(`INSERT INTO track_source(id,track_id,media_variant_id,decision_method) VALUES (?,?,?,'manual')`, uuid.New(), first, variant)
	exec(`UPDATE track_source SET selected=true WHERE track_id=?`, first)
	exec(`DELETE FROM track_source WHERE track_id=?`, first)
	assertTrackEditionRevision(t, db, first, 2)

	write(`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,2),(?,?,?,3)`,
		otherPosition, release, first, uuid.New(), release, first)
	assertTrackEditionRevision(t, db, first, 4)
	write(`UPDATE release_track SET recording_id=?, position=position+10 WHERE track_id=?`, recording, first)
	assertTrackEditionRevision(t, db, first, 7)
	write(`UPDATE release_track SET track_id=? WHERE id=?`, second, position)
	assertTrackEditionRevision(t, db, first, 8)
	assertTrackEditionRevision(t, db, second, 2)
	write(`UPDATE release_track SET medium=1 WHERE id=?`, position)
	assertTrackEditionRevision(t, db, second, 3)
	write(`UPDATE release_track SET release_id=? WHERE id=?`, edition, position)
	assertTrackEditionRevision(t, db, second, 4)
	write(`UPDATE release_track SET id=? WHERE id=?`, uuid.New(), position)
	assertTrackEditionRevision(t, db, second, 5)
	assertTrackEditionRevision(t, db, unrelated, 2)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SAVEPOINT repeated_track`); err != nil {
		t.Fatal(err)
	}
	if _, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `DELETE FROM release_track WHERE track_id=?`, first); err != nil {
		t.Fatal(err)
	}
	if _, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,2)`, otherPosition, release, first); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertTrackEditionRevision(t, db, first, 11)

	_, err = db.ExecContext(ctx, `UPDATE track_edition_revision SET revision=0 WHERE track_id=?`, first)
	assertTrackEditionSQLState(t, err, "23514")
	_, err = db.ExecContext(ctx, `DELETE FROM local_track WHERE id=?`, first)
	assertTrackEditionSQLState(t, err, "23001")
	write(`DELETE FROM release_track WHERE track_id=?`, unrelated)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := deleteLocalCatalogOwners(ctx, tx, "local_track", `DELETE FROM local_track WHERE id=?`, unrelated)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM track_edition_revision WHERE track_id=?)`, unrelated).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("deleted track kept its revision: %t, %v", exists, err)
	}

	exec(`DELETE FROM track_edition_revision WHERE track_id=?`, second)
	err = writeReleasePositionForTest(ctx, db, `UPDATE release_track SET track_id=? WHERE id=?`, second, otherPosition)
	assertTrackEditionSQLState(t, err, "40001")
	assertTrackEditionRevision(t, db, first, 11)
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM release_track WHERE id=? AND track_id=?)`, otherPosition, first).Scan(ctx, &exists); err != nil || !exists {
		t.Fatalf("failed move changed release_track: %t, %v", exists, err)
	}

}

func TestTrackEditionRevisionRejectsSnapshotBeforeWait(t *testing.T) {
	t.Parallel()
	t.Run("release track row", func(t *testing.T) {
		t.Parallel()
		testTrackEditionWait(t, `UPDATE release_track SET position=3 WHERE track_id=?`)
	})
	t.Run("guard row", func(t *testing.T) {
		t.Parallel()
		testTrackEditionWait(t, `INSERT INTO release_track(release_id,track_id,position)
			SELECT release_id,track_id,3 FROM release_track WHERE track_id=?`)
	})
}

func testTrackEditionWait(t *testing.T, contenderSQL string) {
	t.Helper()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	track, release := uuid.New(), uuid.New()
	insertTrackEditionReleases(t, db, release)
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO local_track(id) VALUES (?)`, []any{track}},
		{`INSERT INTO release_medium(release_id,medium) VALUES (?,0)`, []any{release}},
	} {
		if _, err := db.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	testpostgres.SeedCatalogRevisions(t, db)
	if err := writeReleasePositionForTest(ctx, db, `INSERT INTO release_track(release_id,track_id,position) VALUES (?,?,1)`, release, track); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	var pid int
	if err := writer.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	// This takes both the release_track and revision row locks. Updating the
	// same release_track waits before its revision write; inserting another
	// position for that track waits inside the conditional revision update.
	if _, err := writeCatalogEdges(ctx, writer, releasePositionMutation, `UPDATE release_track SET position=2 WHERE track_id=?`, track); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		result <- writeReleasePositionForTest(ctx, db, contenderSQL, track)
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
			t.Fatalf("expected writer to wait, got %v", err)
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
	assertTrackEditionRevision(t, db, track, 3)
	if err := writeReleasePositionForTest(ctx, db, contenderSQL, track); err != nil {
		t.Fatalf("fresh retry failed: %v", err)
	}
	assertTrackEditionRevision(t, db, track, 4)
}

func writeReleasePositionForTest(ctx context.Context, db *bun.DB, statement string, args ...any) error {
	return writeCatalogEdgesForTest(ctx, db, releasePositionMutation, statement, args...)
}

func insertTrackEditionReleases(t *testing.T, db *bun.DB, releases ...uuid.UUID) {
	t.Helper()
	for _, release := range releases {
		if _, err := db.ExecContext(t.Context(), `
			WITH release AS (INSERT INTO local_release(id) VALUES (?) RETURNING id),
			     artist AS (INSERT INTO local_artist(id,name) VALUES (?,'Artist') RETURNING id)
			INSERT INTO release_artist(release_id,artist_id,position,name)
			SELECT release.id,artist.id,0,'Artist' FROM release,artist`, release, uuid.New()); err != nil {
			t.Fatal(err)
		}
	}
}

func assertTrackEditionRevision(t *testing.T, db *bun.DB, track uuid.UUID, want int64) {
	t.Helper()
	var got int64
	if err := db.NewRaw(`SELECT revision FROM track_edition_revision WHERE track_id=?`, track).Scan(t.Context(), &got); err != nil || got != want {
		t.Fatalf("edition revision for %s = %d, %v; want %d", track, got, err, want)
	}
}

func assertTrackEditionSQLState(t *testing.T, err error, want string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != want {
		t.Fatalf("SQL error = %v; want SQLSTATE %s", err, want)
	}
}
