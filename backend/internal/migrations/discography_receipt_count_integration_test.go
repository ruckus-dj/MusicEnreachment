//go:build integration

package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestDiscographyReceiptCountUpgradeAndRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	applyMigrationsThrough(t, db, matchingDeliveryClaimMigration)
	provider, source := evidenceFixture(t, db)
	artist := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,'config',?,0,now(),'[]','[]',1,now())`, source, provider, artist); err != nil {
		t.Fatalf("seed discography snapshot: %v", err)
	}

	applyMigrationsThrough(t, db, discographyReceiptCountMigration)
	var defaulted int
	if err := db.NewRaw(`SELECT count(*) FROM provider_artist_discography WHERE artist_mbid=?
		AND pg_typeof(receipt_capture_count)='bigint'::regtype AND receipt_capture_count=0`, artist).Scan(ctx, &defaulted); err != nil || defaulted != 1 {
		t.Fatalf("discography receipts with bigint default zero = %d, %v; want 1", defaulted, err)
	}
	for _, invalid := range []any{-1, nil} {
		if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET receipt_capture_count=? WHERE artist_mbid=?`, invalid, artist); err == nil {
			t.Fatalf("accepted invalid receipt capture count %v", invalid)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET receipt_capture_count=3 WHERE artist_mbid=?`, artist); err != nil {
		t.Fatalf("store committed receipt capture count: %v", err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("roll back discography receipt count migration: %v", err)
	}
	assertMigrationGroup(t, group, []string{discographyReceiptCountMigration}, "rolled back")
	if columnExists(t, db, "provider_artist_discography", "receipt_capture_count") {
		t.Fatal("discography receipt capture count column survived rollback")
	}
	var revision int64
	if err := db.NewRaw(`SELECT content_revision FROM provider_artist_discography WHERE artist_mbid=?`, artist).Scan(ctx, &revision); err != nil || revision != 1 {
		t.Fatalf("discography content revision after rollback = %d, %v; want 1", revision, err)
	}
}
