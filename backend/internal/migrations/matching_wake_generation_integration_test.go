//go:build integration

package migrations_test

import (
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMatchingWakeGenerationConstraints(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	runID := insertUnquiescedMatchingRunTimestampFixture(t, ctx, db)
	if _, err := db.ExecContext(ctx, `UPDATE public.matching_run SET state='running',
		execution_epoch=4, current_river_job_id=10, active_river_job_id=10,
		active_river_attempt=2, active_execution_epoch=4 WHERE id=?`, runID); err != nil {
		t.Fatalf("seed matching run execution state: %v", err)
	}
	newRunID := insertUnquiescedMatchingRunTimestampFixture(t, ctx, db)
	var defaultedRows int
	if err := db.NewRaw(`SELECT count(*) FROM public.matching_run WHERE id IN (?,?)
		AND pg_typeof(provider_wake_generation)='bigint'::regtype AND provider_wake_generation=0`,
		runID, newRunID).Scan(ctx, &defaultedRows); err != nil || defaultedRows != 2 {
		t.Fatalf("matching runs with bigint generation defaulted to zero = %d, %v; want 2", defaultedRows, err)
	}
	for _, invalid := range []any{-1, nil} {
		if _, err := db.ExecContext(ctx, `UPDATE public.matching_run SET provider_wake_generation=? WHERE id=?`, invalid, runID); err == nil {
			t.Fatalf("accepted invalid provider wake generation %v", invalid)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE public.matching_run SET provider_wake_generation=2147483648 WHERE id=?`, runID); err != nil {
		t.Fatalf("store nonzero bigint provider wake generation: %v", err)
	}

}
