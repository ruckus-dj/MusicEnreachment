//go:build integration

package persistence

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestUpsertMatchingReleaseMediumPreservesExistingValuesPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	releaseID, artistID := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,?)`, artistID, "Artist").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?,?)`, releaseID, "Release").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,?)`, releaseID, artistID, "Artist").Exec(ctx); err != nil {
			return err
		}
		if err := upsertMatchingReleaseMedium(ctx, tx, releaseID, 0, "Disc A", "CD"); err != nil {
			return err
		}
		if err := upsertMatchingReleaseMedium(ctx, tx, releaseID, 0, "Other", "Vinyl"); err != nil {
			return err
		}
		return upsertMatchingReleaseMedium(ctx, tx, releaseID, 0, "", "")
	}); err != nil {
		t.Fatalf("preserve release medium: %v", err)
	}
	var title, format string
	if err := db.NewRaw(`SELECT title,format FROM release_medium WHERE release_id=? AND medium=0`, releaseID).Scan(ctx, &title, &format); err != nil {
		t.Fatalf("read release medium: %v", err)
	}
	if title != "Disc A" || format != "CD" {
		t.Fatalf("medium title/format=%q/%q, want the first accepted values preserved", title, format)
	}
}
