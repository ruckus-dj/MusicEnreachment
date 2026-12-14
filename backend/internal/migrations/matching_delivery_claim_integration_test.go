//go:build integration

package migrations_test

import (
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMatchingDeliveryClaimUpgradeAndRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	applyMigrationsThrough(t, db, matchingWakeGenerationMigration)
	runID := insertUnquiescedMatchingRunTimestampFixture(t, ctx, db)
	if _, err := db.ExecContext(ctx, `INSERT INTO public.matching_delivery (run_id, river_job_id, operation_attempt)
		VALUES (?,10,1)`, runID); err != nil {
		t.Fatalf("seed pre-migration delivery: %v", err)
	}

	applyMigrationsThrough(t, db, matchingDeliveryClaimMigration)
	if _, err := db.ExecContext(ctx, `INSERT INTO public.matching_delivery (run_id, river_job_id, operation_attempt)
		VALUES (?,11,1)`, runID); err != nil {
		t.Fatalf("register delivery without claim history: %v", err)
	}
	var unclaimed int
	if err := db.NewRaw(`SELECT count(*) FROM public.matching_delivery WHERE run_id=?
		AND pg_typeof(claimed_execution_epoch)='bigint'::regtype AND claimed_execution_epoch IS NULL`,
		runID).Scan(ctx, &unclaimed); err != nil || unclaimed != 2 {
		t.Fatalf("existing and new deliveries with null bigint claim = %d, %v; want 2", unclaimed, err)
	}
	for _, invalid := range []int{0, -1} {
		if _, err := db.ExecContext(ctx, `UPDATE public.matching_delivery SET claimed_execution_epoch=? WHERE river_job_id=10`,
			invalid); err == nil {
			t.Fatalf("accepted invalid claimed execution epoch %d", invalid)
		}
	}
	const epoch int64 = 2147483648
	if _, err := db.ExecContext(ctx, `UPDATE public.matching_run SET state='running',
		execution_epoch=?, current_river_job_id=10, active_river_job_id=10,
		active_river_attempt=1, active_execution_epoch=? WHERE id=?`, epoch, epoch, runID); err != nil {
		t.Fatalf("seed matching run execution owner: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE public.matching_delivery delivery SET claimed_execution_epoch=run.execution_epoch,claimed_attempted_at=now()
		FROM public.matching_run run WHERE run.id=delivery.run_id AND delivery.river_job_id=10`); err != nil {
		t.Fatalf("record the run epoch claimed by the delivery: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE public.matching_delivery SET consumed_at=now() WHERE river_job_id=10`); err != nil {
		t.Fatalf("consume claimed delivery: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE public.matching_run SET execution_epoch=?,
		current_river_job_id=11, active_river_job_id=11, active_execution_epoch=? WHERE id=?`, epoch+1, epoch+1, runID); err != nil {
		t.Fatalf("move execution ownership to the next delivery: %v", err)
	}
	var retainedEpoch int64
	if err := db.NewRaw(`SELECT claimed_execution_epoch FROM public.matching_delivery
		WHERE river_job_id=10 AND consumed_at IS NOT NULL AND claimed_attempted_at IS NOT NULL`).Scan(ctx, &retainedEpoch); err != nil || retainedEpoch != epoch {
		t.Fatalf("consumed delivery claim = %d, %v; want %d", retainedEpoch, err, epoch)
	}

	const snapshot = `SELECT jsonb_build_array(to_jsonb(run),
		(SELECT jsonb_agg(to_jsonb(delivery) - 'claimed_execution_epoch' - 'claimed_attempted_at' ORDER BY delivery.id)
		FROM public.matching_delivery delivery WHERE delivery.run_id=run.id))::text
		FROM public.matching_run run WHERE run.id=?`
	var before string
	if err := db.NewRaw(snapshot, runID).Scan(ctx, &before); err != nil {
		t.Fatalf("read run and deliveries before rollback: %v", err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("roll back delivery claim migration: %v", err)
	}
	assertMigrationGroup(t, group, []string{matchingDeliveryClaimMigration}, "rolled back")
	if columnExists(t, db, "matching_delivery", "claimed_execution_epoch") {
		t.Fatal("delivery claim column survived rollback")
	}
	var after string
	if err := db.NewRaw(snapshot, runID).Scan(ctx, &after); err != nil || after != before {
		t.Fatalf("run and deliveries after rollback = %s, %v; want unchanged %s", after, err, before)
	}
}
