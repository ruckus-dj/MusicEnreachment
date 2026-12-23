//go:build integration

package migrations_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestAutomaticAlbumCoordinationConstraints(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	apply, delivery, originalDelivery := uuid.New(), uuid.New(), uuid.New()
	first, second, third, edition := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	key, exhaustedKey := strings.Repeat("a", 64), strings.Repeat("b", 64)
	scope := fmt.Sprintf(`[{"position_id":"%s","work_ids":[]},{"position_id":"%s"},{"position_id":"%s"}]`, first, second, third)
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_evaluation_v1','succeeded','local_fallback_applied','{}',now())`, apply)
	exec(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout)
		VALUES (?,?,?,?,?::jsonb,jsonb_build_object(
			'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":0.7,"policy_version":"test"}'::jsonb,
			'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb))`, apply, delivery, uuid.New(), uuid.New(), scope)

	exec(`INSERT INTO publication_automatic_album_cover_demand
		(apply_operation_id,album_delivery,position_id,edition_id,job_id,fallback,exhausted)
		VALUES (?,?,?,?,17,true,false)`, apply, delivery, second, edition)
	exec(`INSERT INTO publication_automatic_album_lyrics_demand
		(apply_operation_id,album_delivery,position_id,lookup_key,job_id,job_delivery,demanded,exhausted)
		VALUES (?,?,?,?,18,?,true,false),(?,?,?,?,NULL,NULL,true,true),(?,?,?,NULL,NULL,NULL,true,false)`,
		apply, delivery, first, key, originalDelivery, apply, delivery, second, exhaustedKey, apply, delivery, third)
	// Demand follows the grant. Position jobs retain their original delivery.
	exec(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id,done,failed)
		VALUES (?,?,?,19,true,true),(?,?,?,20,false,false)`, apply, delivery, second, apply, delivery, third)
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
		AND EXISTS (SELECT 1 FROM publication_automatic_album_position
			WHERE apply_operation_id=album.apply_operation_id AND album_delivery=? AND album_delivery<>album.album_delivery
				AND position_id=? AND position_job_id=19 AND done AND failed)
		AND EXISTS (SELECT 1 FROM publication_automatic_album_position
			WHERE apply_operation_id=album.apply_operation_id AND album_delivery=? AND album_delivery<>album.album_delivery
				AND position_id=? AND position_job_id=20 AND NOT done AND NOT failed)
		FROM publication_automatic_album album WHERE apply_operation_id=?`,
		scope,
		second, edition, first, key, originalDelivery, second, exhaustedKey, third, delivery, second, delivery, third, apply).
		Scan(ctx, &correct); err != nil || !correct {
		t.Fatalf("delivery rotation lost authorization or coordination: %v, %v", correct, err)
	}
	for _, field := range []string{"first_cover_demand", "first_lyrics_demand", "first_lyrics_lookup", "prerequisites"} {
		_, err := db.ExecContext(ctx, `UPDATE publication_automatic_album SET
			scope=jsonb_set(scope,ARRAY['1',?::text],'null'::jsonb) WHERE apply_operation_id=?`, field, apply)
		if err == nil || !strings.Contains(err.Error(), "publication_automatic_album_scope_authorization_only") {
			t.Fatalf("scope accepted %s: %v", field, err)
		}
	}
}
