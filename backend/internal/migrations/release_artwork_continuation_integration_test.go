//go:build integration

package migrations_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestReleaseArtworkContinuationMigrationGuardsRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, coverArtArchiveResumeGenerationMigration)
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	denyRollback := func() {
		t.Helper()
		if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot remove live release artwork continuation or retry schedules") {
			t.Fatalf("rollback with live continuation authority: %v", err)
		}
	}
	exec(`INSERT INTO library_artwork_delivery (river_job_id,job_kind,job_args,priority,gallery_image_ids,continuation_owed)
		VALUES (1,'library_edition_artwork_v1','{}'::jsonb,4,'["41"]'::jsonb,true)`)
	denyRollback()
	exec(`DELETE FROM library_artwork_delivery WHERE river_job_id=1`)
	release := uuid.New()
	exec(`INSERT INTO cover_art_original_request_budget (release_mbid, original_id, retry_at)
		VALUES (?, '41', clock_timestamp()+interval '1 minute')`, release)
	denyRollback()
	exec(`UPDATE cover_art_original_request_budget SET retry_at=clock_timestamp()-interval '1 second' WHERE release_mbid=?`, release)
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{releaseArtworkContinuationMigration, coverArtOriginalLastFailureMigration, publicationResultReceiptMigration, publicationReconciliationRequiresCurrentMigration, musicBrainzBindingEligibilityMigration, trackEditionRevisionMigration, catalogEdgeRevisionMigration, providerLayoutRevisionMigration, musicBrainzGraphRevisionMigration, musicBrainzEvidenceRevisionMigration, lookupOutcomeMigration, providerDeliveryResultMigration, operationDiagnosticRevisionMigration, matchingWakeGenerationMigration, matchingDeliveryClaimMigration}, "rolled back continuation migration")
}
