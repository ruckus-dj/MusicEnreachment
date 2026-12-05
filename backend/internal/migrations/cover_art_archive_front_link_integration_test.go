//go:build integration

package migrations_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun/migrate"
)

func TestCoverArtArchiveFrontLinkMigrationPreservesAndRestoresBytesPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.Open(t)

	prior := migrate.NewMigrations()
	for _, migration := range loadMigrations(t).Sorted() {
		if migration.Name == coverArtArchiveFrontLinkMigration {
			break
		}
		prior.Add(migration)
	}
	migrator := migrate.NewMigrator(db, prior, migrate.WithMarkAppliedOnSuccess(true))
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("initialize prior migrations: %v", err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("apply prior migrations: %v", err)
	}

	legacyMBID := uuid.New()
	legacyFront := []byte("legacy-standalone-front")
	legacyDigest := sha256.Sum256(legacyFront)
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_release
		(release_mbid, front_status, front_image_id, front_data, front_mime, front_sha256, front_size_bytes, front_checked_at)
		VALUES (?, 'present', '42', ?, 'image/png', ?, ?, now())`,
		legacyMBID, legacyFront, legacyDigest[:], len(legacyFront)).Exec(ctx); err != nil {
		t.Fatalf("seed legacy hinted front: %v", err)
	}

	// Pre-upgrade gallery bytes have no canonical-original proof.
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

	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply front link migration: %v", err)
	}
	var legacyPointer, legacyImageMIME *string
	var legacyBytes []byte
	if err := db.NewRaw(`SELECT front_image_id, front_image_mime, front_data FROM cover_art_archive_release WHERE release_mbid=?`, legacyMBID).
		Scan(ctx, &legacyPointer, &legacyImageMIME, &legacyBytes); err != nil {
		t.Fatal(err)
	}
	if legacyPointer != nil || legacyImageMIME != nil || !bytes.Equal(legacyBytes, legacyFront) {
		t.Fatalf("migration changed standalone front: pointer=%v mime=%v bytes=%q", legacyPointer, legacyImageMIME, legacyBytes)
	}
	var originalMIME *string
	if err := db.NewRaw(`SELECT original_mime FROM cover_art_archive_image WHERE release_mbid=? AND image_id=?`, linkedMBID, imageID).
		Scan(ctx, &originalMIME); err != nil {
		t.Fatal(err)
	}
	if originalMIME != nil {
		t.Fatalf("pre-upgrade gallery bytes were marked proven: %v", originalMIME)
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

	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("roll back front link migration: %v", err)
	}
	assertMigrationGroup(t, group, []string{
		coverArtArchiveFrontLinkMigration, publicationCoverDerivativeMigration, publicationPreparedCandidateMigration,
		operationCompletionReceiptMigration, coverArtArchiveResumeMigration,
		artistPhotoAppleMusicMigration, releaseFrontAppleMusicMigration, publicationCleanupHoldWaitMigration,
		providerSourceEntityChangeMigration, libraryRecordingSearchResultMigration, artistDiscographyCheckpointMigration,
		artistDiscographyMembershipMigration,
		artistLookupOperationMigration, matchingCanonicalDependenciesMigration, musicBrainzEnrichmentMigration, musicBrainzTTLCooldownMigration,
	}, "rolled back front link")

	var restored []byte
	var restoredMIME *string
	if err := db.NewRaw(`SELECT front_data, front_mime FROM cover_art_archive_release WHERE release_mbid=?`, linkedMBID).
		Scan(ctx, &restored, &restoredMIME); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, imageData) || restoredMIME == nil || *restoredMIME != "image/jpeg" {
		t.Fatalf("rollback restored linked front = %q, %v; want image bytes", restored, restoredMIME)
	}
	var preservedImage []byte
	if err := db.NewRaw(`SELECT data FROM cover_art_archive_image WHERE release_mbid=? AND image_id=?`, linkedMBID, imageID).
		Scan(ctx, &preservedImage); err != nil || !bytes.Equal(preservedImage, imageData) {
		t.Fatalf("rollback changed cached image bytes = %q, %v", preservedImage, err)
	}
	if err := db.NewRaw(`SELECT front_data FROM cover_art_archive_release WHERE release_mbid=?`, legacyMBID).
		Scan(ctx, &legacyBytes); err != nil || !bytes.Equal(legacyBytes, legacyFront) {
		t.Fatalf("rollback changed standalone front bytes = %q, %v", legacyBytes, err)
	}
	var removedColumns int
	if err := db.NewRaw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND ((table_name='cover_art_archive_image' AND column_name='original_mime')
			OR (table_name='cover_art_archive_release' AND column_name='front_image_mime'))`).Scan(ctx, &removedColumns); err != nil {
		t.Fatal(err)
	}
	if removedColumns != 0 {
		t.Fatalf("rollback left %d provenance columns behind", removedColumns)
	}
	if relationName(t, db, "cover_art_archive_resume") != nil {
		t.Fatal("rollback left the CAA resume table behind")
	}
}
