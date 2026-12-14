//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestExplicitSourceCleanupRetrySchemaRequiresExactSnapshotAndGrantPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	position, epoch, original, claim := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	snapshot := func(extra bool) string {
		value := `{"version":1,"position_id":"` + position.String() + `","output_epoch":"` + epoch.String() + `","original_operation_id":"` + original.String() + `","original_claim_uuid":"` + claim.String() + `"`
		if extra {
			value += `,"unapproved":"value"`
		}
		return value + `}`
	}
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,safe_error,finished_at)
		VALUES (?,'retry_publication_sources_v1','failed','test',?::jsonb,'settled',now())`, uuid.New(), snapshot(true)).Exec(ctx); err == nil || !strings.Contains(err.Error(), "operation_publication_snapshot_check") {
		t.Fatalf("extra recovery snapshot field accepted: %v", err)
	}
	// Establish that the terminal operation shape used by the rejection cases is
	// valid before testing omissions in otherwise identical snapshots.
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,safe_error,finished_at)
		VALUES (?,'retry_publication_sources_v1','failed','test',?::jsonb,'settled',now())`, uuid.New(), snapshot(false)).Exec(ctx); err != nil {
		t.Fatalf("valid terminal recovery operation rejected: %v", err)
	}
	for _, missing := range []string{"original_operation_id", "original_claim_uuid", "both"} {
		invalid := snapshot(false)
		switch missing {
		case "original_operation_id":
			invalid = strings.Replace(invalid, `,"original_operation_id":"`+original.String()+`"`, "", 1)
		case "original_claim_uuid":
			invalid = strings.Replace(invalid, `,"original_claim_uuid":"`+claim.String()+`"`, "", 1)
		case "both":
			invalid = strings.Replace(invalid, `,"original_operation_id":"`+original.String()+`"`, "", 1)
			invalid = strings.Replace(invalid, `,"original_claim_uuid":"`+claim.String()+`"`, "", 1)
		}
		if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,safe_error,finished_at)
			VALUES (?,'retry_publication_sources_v1','failed','test',?::jsonb,'settled',now())`, uuid.New(), invalid).Exec(ctx); err == nil || !strings.Contains(err.Error(), "operation_publication_snapshot_check") {
			t.Errorf("terminal retry snapshot missing %s accepted: %v", missing, err)
		}
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM pg_constraint WHERE conname IN (
		'source_cleanup_explicit_retry_original_operation_fkey',
		'source_cleanup_explicit_retry_original_claim_fkey',
		'source_cleanup_explicit_retry_one_outstanding',
		'source_cleanup_explicit_retry_consumed_claim_fkey')`).Scan(ctx, &count); err != nil || count != 4 {
		t.Fatalf("explicit retry restrictive/unique constraints=%d err=%v", count, err)
	}
	var matchType string
	if err := db.NewRaw(`SELECT confmatchtype::text FROM pg_constraint WHERE conname='source_cleanup_explicit_retry_consumed_claim_fkey'`).Scan(ctx, &matchType); err != nil || matchType != "s" {
		t.Fatalf("consumed claim foreign key must permit an unconsumed grant: match=%q err=%v", matchType, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM pg_constraint WHERE conrelid='public.source_cleanup_explicit_retry_item'::regclass AND contype='f'`).Scan(ctx, &count); err != nil || count != 3 {
		t.Fatalf("explicit retry item foreign keys=%d err=%v", count, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
		WHERE n.nspname='public' AND p.proname IN (
			'source_cleanup_frontier_transfer_proof',
			'compute_source_cleanup_frontier_transfer_proof',
			'finish_source_cleanup_frontier_transfer_proof',
			'validate_source_cleanup_frontier_transfer_proof',
			'valid_source_cleanup_explicit_retry_binding',
			'assert_source_cleanup_root_abandonment_retired','capture_source_cleanup_root_abandonment',
			'check_source_cleanup_explicit_retry_owner_trigger','check_source_cleanup_recovery_coverage',
			'check_source_cleanup_root_abandonment_retired','protect_source_cleanup_explicit_retry_binding',
			'protect_source_cleanup_explicit_retry_item','protect_source_cleanup_recovery_item','protect_source_cleanup_recovery_state',
			'protect_source_cleanup_retry_frontier','protect_source_cleanup_retry_resolution',
			'reject_source_cleanup_root_abandonment_mutation')`).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("retired source cleanup proof routines=%d err=%v", count, err)
	}
	var stagingRemoved bool
	if err := db.NewRaw(`SELECT to_regclass('public.source_cleanup_frontier_transfer_proof') IS NULL`).Scan(ctx, &stagingRemoved); err != nil || !stagingRemoved {
		t.Fatalf("source cleanup transfer staging table removed=%t err=%v", stagingRemoved, err)
	}
}
