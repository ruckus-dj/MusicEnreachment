//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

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
		if err := upsertMatchingReleaseMedium(ctx, tx, releaseID, 0, "", ""); err != nil {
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

	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `SELECT 1 FROM release_medium WHERE release_id=? AND medium=0 FOR NO KEY UPDATE`, releaseID); err != nil {
		t.Fatal(err)
	}
	reuseCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := db.RunInTx(reuseCtx, nil, func(ctx context.Context, tx bun.Tx) error {
		return upsertMatchingReleaseMedium(ctx, tx, releaseID, 0, "Other", "Vinyl")
	}); err != nil {
		t.Fatalf("reuse populated medium without waiting on the row: %v", err)
	}
}

func TestMatchingReleaseWithoutMaterializableCreditRollsBackPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	releaseID := uuid.New()
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := insertLocalCatalogOwner(ctx, tx, "local_release", releaseID,
			`INSERT INTO local_release(id,title) VALUES (?,'Uncredited release')`, releaseID); err != nil {
			return err
		}
		// Unresolvable credit candidates are skipped; they cannot satisfy
		// the release's requirement for an actual saved artist edge.
		credits := []acceptedArtistCredit{{ProviderKey: uuid.NewString()}}
		return materializeMatchingArtistCredits(ctx, tx, uuid.New(), uuid.New(), releaseID,
			"release_artist", credits, "test-policy", "", false, nil)
	})
	if !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("materialize release without usable credits: %v", err)
	}
	var exists bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM local_release WHERE id=?)`, releaseID).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("release survived failed materialization: exists=%t, err=%v", exists, err)
	}
}
