//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

var errMatchingHandoffInsert = errors.New("injected matching insertion failure")

type failingMatchingHandoffInserter struct{}

func (failingMatchingHandoffInserter) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errMatchingHandoffInsert
}

func TestAnalysisFinishMatchingHandoffIsAtomic(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	fixture := normalizedWorkOperationWithDatabase(t, db, mustFixturePath(t, t.TempDir()), true,
		[]persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}})
	operation := fixture.batchOperation(t)
	if err := fixture.admit(t, ctx, operation); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE operation SET state='running' WHERE id=?`, operation.ID); err != nil {
		t.Fatal(err)
	}
	digest := make([]byte, 32)
	digest[0] = 1
	resultID := domain.MediaVariantID(digest)
	if _, err := db.ExecContext(ctx, `INSERT INTO media_variant
		(size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id)
		VALUES (?,?,?,?,?)`, fixture.work.SizeBytes, digest, time.Now().UTC(), "SHA-256", operation.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',success_sha_variant_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='sha256'`, resultID, fixture.work.ID); err != nil {
		t.Fatal(err)
	}
	delivery := persistence.SourceAnalysisOperationDelivery{Attempt: operation.Attempt, JobID: *operation.RiverJobID}
	finish := func() error {
		return fixture.repository.SettleNormalizedSourceAnalysisDelivery(ctx, operation.ID, delivery, "succeeded", "completed", "")
	}
	fixture.repository.SetRiverInserter(failingMatchingHandoffInserter{})
	if err := finish(); !errors.Is(err, errMatchingHandoffInsert) {
		t.Fatalf("settle with failed insertion = %v", err)
	}
	var state string
	if err := db.NewRaw(`SELECT state FROM operation WHERE id=?`, operation.ID).Scan(ctx, &state); err != nil || state != "running" {
		t.Fatalf("state after rollback = %q, error %v", state, err)
	}
	fixture.repository.SetRiverInserter(openScanEnqueueRiver(t, db))
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event e
		JOIN river_job j ON j.id=e.registered_job_id
		WHERE e.source_operation_id=? AND e.reason='analysis_success' AND e.state='dispatched'
		  AND j.kind=? AND j.args->>'event_id'=e.id::text`, operation.ID, persistence.IncomingMatchingReconcileJobKind).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("registered durable handoffs = %d, error %v", count, err)
	}
}

func TestScanFinishMatchingHandoffIsAtomic(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/matching-handoff")
	scan := newSourceScanOperation(t, ctx, db, root, "running")
	if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(scan, root, nil)); err != nil {
		t.Fatal(err)
	}
	inventory.SetRiverInserter(failingMatchingHandoffInserter{})
	finish := func() error {
		return inventory.FinishSourceScanDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "succeeded", "succeeded", "")
	}
	if err := finish(); !errors.Is(err, errMatchingHandoffInsert) {
		t.Fatalf("finish with failed insertion = %v", err)
	}
	var state string
	if err := db.NewRaw(`SELECT state FROM operation WHERE id=?`, scan.ID).Scan(ctx, &state); err != nil {
		t.Fatal(err)
	}
	if state != "running" {
		t.Fatalf("scan state after rollback = %s", state)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE source_operation_id=?`, scan.ID).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("events after rollback = %d, error %v", count, err)
	}
	inventory.SetRiverInserter(openScanEnqueueRiver(t, db))
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event e
		JOIN river_job j ON j.id=e.registered_job_id
		WHERE e.source_operation_id=? AND e.reason='scan_success' AND e.state='dispatched'
		  AND j.kind=? AND j.args->>'event_id'=e.id::text`, scan.ID, persistence.IncomingMatchingReconcileJobKind).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("registered durable handoffs = %d, error %v", count, err)
	}
}
