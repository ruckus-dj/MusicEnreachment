//go:build integration

package migrations_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCoverArtOriginalRequestBudgetMigrationGuardsRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, mandatoryArtistSearchReceiptMigration)
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	release := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO cover_art_original_request_budget
		(release_mbid, original_id, request_count, claim_token, claim_expires_at)
		VALUES (?, '42', 1, ?, clock_timestamp()-interval '1 second')`, release, uuid.New()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard retained cover art original request authority") {
		t.Fatalf("rollback with expired but consumed claim = %v", err)
	}
	var count, history int
	if err := db.NewRaw(`SELECT request_count FROM cover_art_original_request_budget WHERE release_mbid=?`, release).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("retained charge after refused rollback = %d, %v", count, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM bun_migrations WHERE name=?`, coverArtOriginalRequestBudgetMigration).Scan(ctx, &history); err != nil || history != 1 {
		t.Fatalf("migration history after refused rollback = %d, %v", history, err)
	}
	if _, err := db.NewRaw(`UPDATE cover_art_original_request_budget
		SET request_count=0, claim_expires_at=NULL WHERE release_mbid=?`, release).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO cover_art_original_request_used_token (release_mbid, original_id, token)
		SELECT release_mbid, original_id, claim_token FROM cover_art_original_request_budget
		WHERE release_mbid=?`, release).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard retained cover art original request authority") {
		t.Fatalf("rollback with refunded token history = %v", err)
	}
	if _, err := db.NewRaw(`DELETE FROM cover_art_original_request_used_token WHERE release_mbid=?`, release).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`DELETE FROM cover_art_original_request_budget WHERE release_mbid=?`, release).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{coverArtOriginalRequestBudgetMigration, coverArtOriginalRequestProgressMigration, coverArtArchiveResumeGenerationMigration, releaseArtworkContinuationMigration, coverArtOriginalLastFailureMigration, publicationResultReceiptMigration, publicationReconciliationRequiresCurrentMigration, musicBrainzBindingEligibilityMigration, trackEditionRevisionMigration, catalogEdgeRevisionMigration, providerLayoutRevisionMigration, musicBrainzGraphRevisionMigration, musicBrainzEvidenceRevisionMigration, lookupOutcomeMigration, providerDeliveryResultMigration, operationDiagnosticRevisionMigration, matchingWakeGenerationMigration, matchingDeliveryClaimMigration}, "rolled back migrations")
}

func TestCoverArtOriginalRequestProgressMigrationBackfillsOnlyEvidence(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, coverArtOriginalRequestBudgetMigration)
	release := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO cover_art_original_request_budget
		(release_mbid, original_id, request_count, claim_token, claim_expires_at,
		representation_mime, representation_etag, representation_total_bytes, confirmed_prefix_bytes)
		VALUES (?, '41', 4, ?, clock_timestamp()+interval '10 minutes', 'image/png', '"seed"', 100, 8),
		       (?, '42', 3, NULL, NULL, 'image/png', '"zero"', 100, 0)`,
		release, uuid.New(), release).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var count, misses, bytes, cacheRows, witnesses int
	if err := db.NewRaw(`SELECT b.request_count, b.no_progress_streak, p.confirmed_prefix_bytes,
		(SELECT count(*) FROM cover_art_archive_release WHERE release_mbid=b.release_mbid),
		(SELECT count(*) FROM cover_art_original_request_progress WHERE release_mbid=b.release_mbid)
		FROM cover_art_original_request_budget b JOIN cover_art_original_request_progress p USING (release_mbid, original_id)
		WHERE b.release_mbid=? AND b.original_id='41' AND p.mime='image/png'
		AND p.etag='"seed"' AND p.total_size_bytes=100`, release).Scan(ctx, &count, &misses, &bytes, &cacheRows, &witnesses); err != nil {
		t.Fatal(err)
	}
	if count != 4 || misses != 0 || bytes != 8 || cacheRows != 1 || witnesses != 1 {
		t.Fatalf("migrated count/streak/bytes/cache rows/witnesses = %d/%d/%d/%d/%d; want 4/0/8/1/1", count, misses, bytes, cacheRows, witnesses)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard retained cover art original request progress authority") {
		t.Fatalf("rollback with retained witness = %v", err)
	}
}
