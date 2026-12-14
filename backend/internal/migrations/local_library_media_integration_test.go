//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReleaseTrackRequiresExplicitMediumPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	release, artist, track := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id) VALUES (?)`, artist); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id) VALUES (?)`, release); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?)`, release, artist); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO local_track(id) VALUES (?)`, track)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	const insertPosition = `INSERT INTO release_track(release_id,medium,position,track_id) VALUES (?,1,0,?)`
	_, err := db.ExecContext(ctx, insertPosition, release, track)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("insert without medium: %v; want foreign-key violation", err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO release_medium(release_id,medium) VALUES (?,1)`, release); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, insertPosition, release, track); err != nil {
		t.Fatal(err)
	}
}
