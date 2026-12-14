//go:build integration

package migrations_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCoverArtOriginalLastFailureMigrationKeepsHistoryUnknown(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, releaseArtworkContinuationMigration)
	edition := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO cover_art_original_request_budget
		(release_mbid, original_id, request_count, state, reason) VALUES (?, '41', 30, 'exhausted', 'request_limit')`, edition); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var unknown bool
	if err := db.NewRaw(`SELECT last_failure_reason IS NULL AND last_failure_stage IS NULL
		AND last_failure_http_status IS NULL AND last_failure_duration_ms IS NULL AND last_failure_duration_basis IS NULL
		FROM cover_art_original_request_budget WHERE release_mbid=?`, edition).Scan(ctx, &unknown); err != nil || !unknown {
		t.Fatalf("migration backfilled a wire observation: %v, %v", unknown, err)
	}
	for _, invalid := range []struct {
		name             string
		reason, stage    string
		status, duration *int
		basis            *string
	}{
		{name: "unknown reason", reason: "https://private.example/caa", stage: "http_request"},
		{name: "unknown stage", reason: "http_deadline", stage: "private token"},
		{name: "redirect", reason: "http_deadline", stage: "http_request", status: new(307)},
		{name: "unpaired duration", reason: "http_deadline", stage: "processing_response", status: new(206), duration: new(300)},
		{name: "unknown basis", reason: "http_deadline", stage: "processing_response", status: new(206), duration: new(300), basis: new("private basis")},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			_, err := db.ExecContext(t.Context(), `UPDATE cover_art_original_request_budget SET
				last_failure_reason=?, last_failure_stage=?, last_failure_http_status=?,
				last_failure_duration_ms=?, last_failure_duration_basis=? WHERE release_mbid=?`,
				invalid.reason, invalid.stage, invalid.status, invalid.duration, invalid.basis, edition)
			if err == nil || !strings.Contains(err.Error(), "cover_art_original_request_last_failure_shape") {
				t.Fatalf("unsafe observation not rejected: %v", err)
			}
		})
	}
	if _, err := db.ExecContext(ctx, `UPDATE cover_art_original_request_budget SET
		last_failure_reason='http_deadline', last_failure_stage='processing_response', last_failure_http_status=206,
		last_failure_duration_ms=300, last_failure_duration_basis='response_body' WHERE release_mbid=?`, edition); err != nil {
		t.Fatal(err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{coverArtOriginalLastFailureMigration, publicationResultReceiptMigration, publicationReconciliationRequiresCurrentMigration, musicBrainzBindingEligibilityMigration, trackEditionRevisionMigration, catalogEdgeRevisionMigration, providerLayoutRevisionMigration, musicBrainzGraphRevisionMigration, musicBrainzEvidenceRevisionMigration, lookupOutcomeMigration, providerDeliveryResultMigration, operationDiagnosticRevisionMigration, matchingWakeGenerationMigration, matchingDeliveryClaimMigration}, "rolled back failure migration")
	var count int
	if err := db.NewRaw(`SELECT request_count FROM cover_art_original_request_budget WHERE release_mbid=?`, edition).
		Scan(ctx, &count); err != nil || count != 30 {
		t.Fatalf("rollback changed original budget: %d, %v", count, err)
	}
}
