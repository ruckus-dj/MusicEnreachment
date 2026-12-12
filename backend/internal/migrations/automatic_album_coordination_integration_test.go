//go:build integration

package migrations_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"
)

func TestAutomaticAlbumCoordinationUpgradeAndRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	applyMigrationsThrough(t, db, firstLyricsPositionResultMigration)
	exec(`CREATE TABLE river_job (id bigint PRIMARY KEY, kind text NOT NULL, args jsonb NOT NULL)`)
	apply, delivery, originalDelivery := uuid.New(), uuid.New(), uuid.New()
	first, second, third, edition := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	key, exhaustedKey := strings.Repeat("a", 64), strings.Repeat("b", 64)
	exec(`INSERT INTO river_job VALUES (18,'automatic_album_first_lyrics_v1',
		jsonb_build_object('apply_operation_id',?::uuid,'delivery',?::uuid,'position_id',?::uuid,'lookup_key',?::text))`,
		apply, originalDelivery, first, key)
	scope := fmt.Sprintf(`[
		{"position_id":"%s","work_ids":[],"first_lyrics_demand":true,"first_lyrics_lookup":{"key":"%s","job_id":18},
		 "first_cover_demand":{"position_id":"%s","edition_id":"%s","job_id":17,"fallback":true}},
		{"position_id":"%s","first_lyrics_demand":true,"first_lyrics_lookup":{"key":"%s","job_id":0,"exhausted":true},
		 "prerequisites":{"position_job_id":19,"done":true,"failed":true}},
		{"position_id":"%s","first_lyrics_demand":true,"prerequisites":{}}
	]`, first, key, second, edition, second, exhaustedKey, third)
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_evaluation_v1','succeeded','local_fallback_applied','{}',now())`, apply)
	exec(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout)
		VALUES (?,?,?,?,?::jsonb,jsonb_build_object(
			'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":0.7,"policy_version":"test"}'::jsonb,
			'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb))`, apply, delivery, uuid.New(), uuid.New(), scope)

	applyMigrationsThrough(t, db, automaticAlbumCoordinationMigration)
	nextDelivery := uuid.New()
	exec(`UPDATE publication_automatic_album SET album_delivery=? WHERE apply_operation_id=?`, nextDelivery, apply)
	var correct bool
	if err := db.NewRaw(`SELECT album.scope=?::jsonb
		AND EXISTS (SELECT 1 FROM publication_automatic_album_cover_demand
			WHERE apply_operation_id=album.apply_operation_id AND album_delivery=album.album_delivery
				AND position_id=? AND edition_id=? AND job_id=17 AND fallback AND NOT exhausted)
		AND EXISTS (SELECT 1 FROM publication_automatic_album_lyrics_demand
			WHERE apply_operation_id=album.apply_operation_id AND album_delivery=album.album_delivery
				AND position_id=? AND lookup_key=? AND job_id=18 AND job_delivery=? AND demanded AND NOT exhausted)
		AND EXISTS (SELECT 1 FROM publication_automatic_album_lyrics_demand
			WHERE apply_operation_id=album.apply_operation_id AND album_delivery=album.album_delivery
				AND position_id=? AND lookup_key=? AND job_id IS NULL AND job_delivery IS NULL AND demanded AND exhausted)
		AND EXISTS (SELECT 1 FROM publication_automatic_album_lyrics_demand
			WHERE apply_operation_id=album.apply_operation_id AND album_delivery=album.album_delivery
				AND position_id=? AND lookup_key IS NULL AND demanded AND NOT exhausted)
		AND EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position
			WHERE apply_operation_id=album.apply_operation_id AND album_delivery=album.album_delivery
				AND position_id=? AND position_job_id=19 AND done AND failed)
		AND EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position
			WHERE apply_operation_id=album.apply_operation_id AND album_delivery=album.album_delivery
				AND position_id=? AND position_job_id IS NULL AND NOT done AND NOT failed)
		FROM publication_automatic_album album WHERE apply_operation_id=?`,
		fmt.Sprintf(`[{"position_id":"%s","work_ids":[]},{"position_id":"%s"},{"position_id":"%s"}]`, first, second, third),
		second, edition, first, key, originalDelivery, second, exhaustedKey, third, second, third, apply).
		Scan(ctx, &correct); err != nil || !correct {
		t.Fatalf("migration or delivery rotation lost authorization or coordination: %v, %v", correct, err)
	}
	for _, field := range []string{"first_cover_demand", "first_lyrics_demand", "first_lyrics_lookup", "prerequisites"} {
		_, err := db.ExecContext(ctx, `UPDATE publication_automatic_album SET
			scope=jsonb_set(scope,ARRAY['1',?::text],'null'::jsonb) WHERE apply_operation_id=?`, field, apply)
		if err == nil || !strings.Contains(err.Error(), "publication_automatic_album_scope_authorization_only") {
			t.Fatalf("scope accepted %s: %v", field, err)
		}
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{automaticAlbumCoordinationMigration}, "rolled back coordination")
	if err := db.NewRaw(`SELECT scope=?::jsonb FROM publication_automatic_album WHERE apply_operation_id=?`,
		scope, apply).Scan(ctx, &correct); err != nil || !correct {
		t.Fatalf("coordination did not round-trip: %v, %v", correct, err)
	}
}

func applyMigrationsThrough(t *testing.T, db *bun.DB, version string) {
	t.Helper()
	collection := migrate.NewMigrations()
	for _, migration := range loadMigrations(t).Sorted() {
		if migration.Name <= version {
			collection.Add(migration)
		}
	}
	migrator := migrate.NewMigrator(db, collection, migrate.WithMarkAppliedOnSuccess(true))
	if err := migrator.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
}
