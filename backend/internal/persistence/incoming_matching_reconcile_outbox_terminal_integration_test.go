//go:build integration

package persistence_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMatchingReconciliationTerminalRecoveryIsExactPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSourceInventoryRepository(db)
	client := openScanEnqueueRiver(t, db)
	if err := persistence.NewIncomingGroupingRepository(db).RefreshIfNeeded(ctx, func(
		_ []persistence.IncomingGroupingCapture, groups []persistence.IncomingGroupingGroup,
	) ([]persistence.IncomingGroupingGroup, error) {
		return groups, nil
	}); err != nil {
		t.Fatal(err)
	}
	first, second, pending := uuid.New(), uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO incoming_matching_reconcile_event (id,reason) VALUES (?,'current')`, first).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.DispatchNewMatchingReconciliations(ctx, client); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO incoming_matching_reconcile_event (id,reason) VALUES (?,'current')`, second).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.DispatchNewMatchingReconciliations(ctx, client); err != nil {
		t.Fatal(err)
	}
	a, err := repository.GetIncomingMatchingReconciliationEvent(ctx, first)
	if err != nil || a.RegisteredJobID == nil {
		t.Fatalf("first delivery: %+v, %v", a, err)
	}
	b, err := repository.GetIncomingMatchingReconciliationEvent(ctx, second)
	if err != nil || b.RegisteredJobID == nil {
		t.Fatalf("second delivery: %+v, %v", b, err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id IN (?,?)`, *a.RegisteredJobID, *b.RegisteredJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO incoming_matching_reconcile_event (id,reason) VALUES (?,'current')`, pending).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverMatchingReconciliationForTerminalJob(ctx, client, *a.RegisteredJobID); err != nil {
		t.Fatal(err)
	}
	recovered, err := repository.GetIncomingMatchingReconciliationEvent(ctx, first)
	if err != nil || recovered.RegisteredJobID == nil || *recovered.RegisteredJobID == *a.RegisteredJobID || recovered.DeliveryEpoch != a.DeliveryEpoch+1 {
		t.Fatalf("recovered event: %+v, %v", recovered, err)
	}
	untouched, err := repository.GetIncomingMatchingReconciliationEvent(ctx, second)
	if err != nil || untouched.RegisteredJobID == nil || *untouched.RegisteredJobID != *b.RegisteredJobID {
		t.Fatalf("unrelated delivery changed: %+v, %v", untouched, err)
	}
	queued, err := repository.GetIncomingMatchingReconciliationEvent(ctx, pending)
	if err != nil || queued.State != "pending" {
		t.Fatalf("pending event changed: %+v, %v", queued, err)
	}
	if err := repository.RecoverMatchingReconciliationForTerminalJob(ctx, client, *a.RegisteredJobID); err != nil {
		t.Fatal(err)
	}
	again, err := repository.GetIncomingMatchingReconciliationEvent(ctx, first)
	if err != nil || again.RegisteredJobID == nil || *again.RegisteredJobID != *recovered.RegisteredJobID {
		t.Fatalf("duplicate terminal notification changed delivery: %+v, %v", again, err)
	}

	// No listener consumes these events. A bounded catch-up covers both
	// pending registration and a terminal owner pruned before recovery.
	if _, err := db.NewRaw(`DELETE FROM river_job WHERE id=?`, *b.RegisteredJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO incoming_matching_reconcile_event (id,source_operation_id,source_attempt,reason)
		SELECT gen_random_uuid(),gen_random_uuid(),1,'analysis_success' FROM generate_series(1,128)`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverMatchingReconciliationBatch(ctx, client, nil); err != nil {
		t.Fatal(err)
	}
	assertPending := func(want int) {
		t.Helper()
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE state='pending'`).Scan(ctx, &count); err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("pending reconciliation obligations = %d, want %d", count, want)
		}
	}
	assertPending(2)
	if err := repository.RecoverMatchingReconciliationBatch(ctx, client, nil); err != nil {
		t.Fatal(err)
	}
	assertPending(0)
	missing, err := repository.GetIncomingMatchingReconciliationEvent(ctx, second)
	if err != nil || missing.RegisteredJobID == nil || *missing.RegisteredJobID == *b.RegisteredJobID || missing.DeliveryEpoch != b.DeliveryEpoch+1 {
		t.Fatalf("pruned delivery not replaced exactly once: %+v, %v", missing, err)
	}
	live, err := repository.GetIncomingMatchingReconciliationEvent(ctx, first)
	if err != nil || live.RegisteredJobID == nil || *live.RegisteredJobID != *recovered.RegisteredJobID {
		t.Fatalf("catch-up replaced live delivery: %+v, %v", live, err)
	}
}
