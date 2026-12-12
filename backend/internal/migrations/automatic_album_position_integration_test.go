//go:build integration

package migrations_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestAutomaticAlbumPositionUpgradeAndRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	applyMigrationsThrough(t, db, initialSchemaMigration)
	ledgerGroup := []string{automaticAlbumPositionMigration, firstLyricsPositionResultMigration}

	apply, delivery, release := uuid.New(), uuid.New(), uuid.New()
	active, done, legacy, missing := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := fmt.Sprintf(`[
		{"position_id":"%s","prerequisites":{"current_data":true,"position_job_id":17},"first_lyrics_demand":true,"work_ids":[]},
		{"position_id":"%s","prerequisites":{"current_data":true,"done":true,"failed":true},"first_cover_demand":{"position_id":"%s"}},
		{"position_id":"%s","prerequisites":{"position_job_id":21,"legacy_payload":{"retain":true}}}
	]`, active, done, done, legacy)
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_evaluation_v1','succeeded','local_fallback_applied','{}',now())`, apply)
	exec(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout)
		VALUES (?,?,?, ?,?::jsonb,jsonb_build_object(
			'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":0.7,"policy_version":"test"}'::jsonb,
			'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb))`, apply, delivery, uuid.New(), release, scope)

	applyMigrationsThrough(t, db, firstLyricsPositionResultMigration)
	var migrated bool
	if err := db.NewRaw(`SELECT album.scope=(?::jsonb #- '{0,prerequisites}' #- '{1,prerequisites}')
		AND (SELECT count(*) FROM publication_automatic_album_position WHERE apply_operation_id=album.apply_operation_id)=2
		AND EXISTS (SELECT 1 FROM publication_automatic_album_position WHERE apply_operation_id=album.apply_operation_id
			AND album_delivery=album.album_delivery AND position_id=? AND position_job_id=17 AND NOT done AND NOT failed)
		AND EXISTS (SELECT 1 FROM publication_automatic_album_position WHERE apply_operation_id=album.apply_operation_id
			AND album_delivery=album.album_delivery AND position_id=? AND position_job_id IS NULL AND done AND failed)
		FROM publication_automatic_album album WHERE apply_operation_id=?`,
		scope, active, done, apply).Scan(ctx, &migrated); err != nil || !migrated {
		t.Fatalf("migration did not preserve scope and convert exact ownership: %t, %v", migrated, err)
	}

	assertRefused := func() {
		t.Helper()
		_, err := migrations.RollbackLastGroup(ctx, db)
		if err == nil || !strings.Contains(err.Error(), "retained delivery authority") {
			t.Fatalf("unsafe rollback = %v", err)
		}
		if relationName(t, db, "publication_automatic_album_position") == nil {
			t.Fatal("refused rollback discarded the position ledger")
		}
	}
	exec(`UPDATE publication_automatic_album_position SET album_delivery=? WHERE apply_operation_id=? AND position_id=?`, uuid.New(), apply, active)
	assertRefused()
	exec(`UPDATE publication_automatic_album_position SET album_delivery=? WHERE apply_operation_id=? AND position_id=?`, delivery, apply, active)
	exec(`INSERT INTO publication_automatic_album_position(apply_operation_id,position_id,album_delivery,position_job_id)
		VALUES (?,?,?,23)`, apply, missing, delivery)
	assertRefused()
	exec(`DELETE FROM publication_automatic_album_position WHERE apply_operation_id=? AND position_id=?`, apply, missing)
	// Consumed rows may outlive their original album delivery without becoming
	// runnable. Their old JSON form did not carry that historical delivery.
	exec(`UPDATE publication_automatic_album_position SET album_delivery=? WHERE apply_operation_id=? AND position_id=?`, uuid.New(), apply, done)

	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, ledgerGroup, "rolled back upgrade")
	var restored bool
	if err := db.NewRaw(`SELECT scope=?::jsonb FROM publication_automatic_album WHERE apply_operation_id=?`,
		scope, apply).Scan(ctx, &restored); err != nil || !restored {
		t.Fatalf("baseline scope did not round-trip: %t, %v", restored, err)
	}
}
