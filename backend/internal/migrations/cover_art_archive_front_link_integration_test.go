//go:build integration

package migrations_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCoverArtArchiveFrontLinkMigrationPreservesAndRestoresBytesPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.Open(t)

	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}

	linkedMBID := uuid.New()
	imageID := "43"
	imageData := []byte("cached-linked-front")
	imageDigest := sha256.Sum256(imageData)
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)`, linkedMBID).Exec(ctx); err != nil {
		t.Fatalf("seed linked release: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_image
		(release_mbid, image_id, data, mime, sha256, size_bytes, downloaded_at)
		VALUES (?, ?, ?, 'image/jpeg', ?, ?, now())`,
		linkedMBID, imageID, imageData, imageDigest[:], len(imageData)).Exec(ctx); err != nil {
		t.Fatalf("seed linked image: %v", err)
	}

	// Simulate a canonical proof, then link the exact front.
	if _, err := db.NewRaw(`UPDATE cover_art_archive_image SET original_mime='image/jpeg'
		WHERE release_mbid=? AND image_id=?`, linkedMBID, imageID).Exec(ctx); err != nil {
		t.Fatalf("mark canonical original: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release
		SET front_status='present', front_image_id=?, front_image_mime='image/jpeg', front_checked_at=now()
		WHERE release_mbid=?`, imageID, linkedMBID).Exec(ctx); err != nil {
		t.Fatalf("seed linked front: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release SET front_data=? WHERE release_mbid=?`, imageData, linkedMBID).Exec(ctx); err == nil {
		t.Fatal("linked front accepted a second byte copy")
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release SET front_image_id='999' WHERE release_mbid=?`, linkedMBID).Exec(ctx); err == nil {
		t.Fatal("front linked an image that does not belong to the release")
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release SET front_image_mime='image/png' WHERE release_mbid=?`, linkedMBID).Exec(ctx); err == nil {
		t.Fatal("front linked an unproven MIME for its image")
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release SET front_image_mime=NULL WHERE release_mbid=?`, linkedMBID).Exec(ctx); err == nil {
		t.Fatal("linked front accepted a missing proven MIME")
	}

	// A proven image from another release must not satisfy the composite FK.
	otherMBID := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)`, otherMBID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_image
		(release_mbid, image_id, data, mime, sha256, size_bytes, downloaded_at, original_mime)
		VALUES (?, ?, ?, 'image/jpeg', ?, ?, now(), 'image/jpeg')`,
		otherMBID, imageID, imageData, imageDigest[:], len(imageData)).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	crossMBID := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)`, crossMBID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release
		SET front_status='present', front_image_id=?, front_image_mime='image/jpeg', front_checked_at=now()
		WHERE release_mbid=?`, imageID, crossMBID).Exec(ctx); err == nil {
		t.Fatal("front linked a proven image from another release")
	}

	// Listing-only bytes are not proven and cannot satisfy the front FK.
	listingMBID := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)`, listingMBID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_image
		(release_mbid, image_id, data, mime, sha256, size_bytes, downloaded_at)
		VALUES (?, '45', ?, 'image/jpeg', ?, ?, now())`,
		listingMBID, imageData, imageDigest[:], len(imageData)).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release
		SET front_status='present', front_image_id='45', front_image_mime='image/jpeg', front_checked_at=now()
		WHERE release_mbid=?`, listingMBID).Exec(ctx); err == nil {
		t.Fatal("front linked listing-only bytes without canonical proof")
	}

	noDataMBID := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)`, noDataMBID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_image (release_mbid, image_id) VALUES (?, '44')`, noDataMBID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_image SET original_mime='image/png'
		WHERE release_mbid=? AND image_id='44'`, noDataMBID).Exec(ctx); err == nil {
		t.Fatal("canonical proof was accepted without cached bytes")
	}

	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded retained cover data")
	}
}
