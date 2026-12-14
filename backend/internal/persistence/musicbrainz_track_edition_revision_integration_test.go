//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// The merge's final compare-and-swap is already uncommitted when the layout
// writer starts. The writer must retain the statement's original snapshot.
func TestTrackEditionRevisionReverseOrdering(t *testing.T) {
	for _, commitWinner := range []bool{true, false} {
		name := "rollback"
		if commitWinner {
			name = "commit"
		}
		t.Run(name, func(t *testing.T) {
			db := testpostgres.OpenMigrated(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			release, track, other, position, otherPosition := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
			artist := uuid.New()
			setup, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = setup.Rollback() }()
			for _, step := range []struct {
				query string
				args  []any
			}{
				{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
				{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
				{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist','')`, []any{release, artist}},
				{`INSERT INTO local_track(id,title) VALUES (?,'track'),(?,'other')`, []any{track, other}},
				{`INSERT INTO release_medium(release_id,medium) VALUES (?,0),(?,1)`, []any{release, release}},
				{`INSERT INTO release_track(id,release_id,track_id,medium,position) VALUES (?,?,?,0,0),(?,?,?,0,1)`,
					[]any{position, release, track, otherPosition, release, other}},
			} {
				if _, err := setup.ExecContext(ctx, step.query, step.args...); err != nil {
					t.Fatal(err)
				}
			}
			if err := setup.Commit(); err != nil {
				t.Fatal(err)
			}
			testpostgres.SeedCatalogRevisions(t, db)
			var revision int64
			if err := db.NewRaw(`SELECT revision FROM track_edition_revision WHERE track_id=?`, track).Scan(ctx, &revision); err != nil {
				t.Fatal(err)
			}
			winner, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = winner.Rollback() }()
			var pid int
			if err := winner.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
				t.Fatal(err)
			}
			if err := advanceMusicBrainzTrackEditionRevisions(ctx, winner, []musicBrainzTrackEditionRevision{{TrackID: track, Revision: revision}}); err != nil {
				t.Fatalf("winner CAS: %v", err)
			}

			// A real layout write for a different track must complete while the
			// winner still owns its uncommitted revision update.
			if err := writeReleasePositionForTest(ctx, db, `UPDATE release_track SET medium=1 WHERE id=?`, otherPosition); err != nil {
				t.Fatalf("unrelated layout update: %v", err)
			}
			done := make(chan error, 1)
			go func() {
				done <- writeReleasePositionForTest(ctx, db, `UPDATE release_track SET medium=1 WHERE id=?`, position)
			}()
			waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
			if commitWinner {
				err = winner.Commit()
			} else {
				err = winner.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err = <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if commitWinner {
				var pgerr *pgconn.PgError
				if !errors.As(err, &pgerr) || pgerr.Code != "40001" {
					t.Fatalf("stale layout update = %v, want SQLSTATE 40001", err)
				}
				var medium int
				if err := db.NewRaw(`SELECT medium FROM release_track WHERE id=?`, position).Scan(ctx, &medium); err != nil || medium != 0 {
					t.Fatalf("failed update left medium=%d, err=%v", medium, err)
				}
				if err := writeReleasePositionForTest(ctx, db, `UPDATE release_track SET medium=1 WHERE id=?`, position); err != nil {
					t.Fatalf("fresh retry: %v", err)
				}
			} else if err != nil {
				t.Fatalf("layout update after rollback: %v", err)
			}
			var finalRevision int64
			var finalMedium int
			if err := db.NewRaw(`SELECT r.revision, p.medium FROM track_edition_revision r JOIN release_track p ON p.track_id=r.track_id WHERE p.id=?`, position).Scan(ctx, &finalRevision, &finalMedium); err != nil {
				t.Fatal(err)
			}
			want := revision + 1
			if commitWinner {
				want++
			}
			if finalRevision != want || finalMedium != 1 {
				t.Fatalf("final revision=%d medium=%d, want %d and 1", finalRevision, finalMedium, want)
			}
		})
	}
}

func TestTrackEditionRevisionBatchStaleRollsBackPartialAdvance(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	first, stale := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'first'),(?,'stale')`, first, stale); err != nil {
		t.Fatal(err)
	}
	testpostgres.SeedCatalogRevisions(t, db)
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return advanceMusicBrainzTrackEditionRevisions(ctx, tx, []musicBrainzTrackEditionRevision{
			{TrackID: first, Revision: 1},
			{TrackID: stale, Revision: 2},
		})
	})
	if !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("mixed batch = %v, want stale", err)
	}
	var firstRevision, staleRevision int64
	if err := db.NewRaw(`SELECT (SELECT revision FROM track_edition_revision WHERE track_id=?),
		(SELECT revision FROM track_edition_revision WHERE track_id=?)`, first, stale).Scan(ctx, &firstRevision, &staleRevision); err != nil {
		t.Fatal(err)
	}
	if firstRevision != 1 || staleRevision != 1 {
		t.Fatalf("batch rollback left revisions %d, %d; want 1, 1", firstRevision, staleRevision)
	}
}
