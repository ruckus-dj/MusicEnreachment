//go:build integration

package migrations_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCoverArtArchiveResumeGenerationMigrationPreservesCheckpoints(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, coverArtOriginalRequestProgressMigration)
	release := uuid.New()
	data := []byte{1, 2, 3}
	updatedAt := time.Now().UTC().Truncate(time.Microsecond).Add(-12 * time.Hour)
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)`, release).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO cover_art_archive_resume (release_mbid,image_id,mime,etag,total_size_bytes,data,updated_at)
		VALUES (?,'42','image/png','"seed"',10,?,?), (?,'42','image/jpeg','"seed"',10,?,?)`,
		release, data, updatedAt, release, data, updatedAt).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var png, jpeg uuid.UUID
	if err := db.NewRaw(`SELECT png.generation, jpeg.generation
		FROM cover_art_archive_resume png JOIN cover_art_archive_resume jpeg USING (release_mbid,image_id)
		WHERE release_mbid=? AND png.mime='image/png' AND jpeg.mime='image/jpeg'`, release).
		Scan(ctx, &png, &jpeg); err != nil || png == uuid.Nil || jpeg == uuid.Nil || png == jpeg {
		t.Fatalf("expected distinct backfilled generations, got %s and %s: %v", png, jpeg, err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{coverArtArchiveResumeGenerationMigration, releaseArtworkContinuationMigration, coverArtOriginalLastFailureMigration, publicationResultReceiptMigration, publicationReconciliationRequiresCurrentMigration, musicBrainzBindingEligibilityMigration, trackEditionRevisionMigration, catalogEdgeRevisionMigration, providerLayoutRevisionMigration, musicBrainzGraphRevisionMigration, musicBrainzEvidenceRevisionMigration, lookupOutcomeMigration, providerDeliveryResultMigration, operationDiagnosticRevisionMigration, matchingWakeGenerationMigration, matchingDeliveryClaimMigration}, "rolled back migrations")
	var got []byte
	var written time.Time
	if err := db.NewRaw(`SELECT data, updated_at FROM cover_art_archive_resume
		WHERE release_mbid=? AND image_id='42' AND mime='image/png'`, release).
		Scan(ctx, &got, &written); err != nil || !bytes.Equal(got, data) || !written.Equal(updatedAt) {
		t.Fatalf("migration round trip changed prefix bytes or TTL: %v, %v, %v", got, written, err)
	}
}
