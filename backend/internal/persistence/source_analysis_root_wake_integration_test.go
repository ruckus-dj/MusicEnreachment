//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

var errRootWakeInsert = errors.New("injected root wake failure")

type failingRootWakeInserter struct{ RiverInserter }

func (f failingRootWakeInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if _, ok := args.(SourceAnalysisRootWakeArgs); ok {
		return nil, errRootWakeInsert
	}
	return f.RiverInserter.InsertTx(ctx, tx, args, opts)
}

func TestSourceAnalysisRootWakeScanSettlement(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	root := publishTestRoot(t, ctx, db, "/wake")
	older := publishTestScan(t, ctx, db, root.ID)
	finishPublishTestScan(t, ctx, db, older)
	empty := publishTestScan(t, ctx, db, root.ID)
	inventory := NewSourceInventoryRepository(db)
	inventory.SetRiverInserter(client)
	if err := inventory.FinishSourceScanDelivery(ctx, empty.ID, empty.Attempt, *empty.RiverJobID, "failed", "failed", "scan failed"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, SourceAnalysisRootWakeJobKind).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("wake count without pending work = %d, %v", count, err)
	}
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	location := SourceLocation{ID: uuid.New(), SourceRootID: root.ID, RelativePath: "older.flac", SizeBytes: 10, Mtime: stamp, LastSeenScanGeneration: 1, ProbeStatus: SourceProbeStatusAudio}
	if _, err := db.NewInsert().Model(&location).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	work := SourceAnalysisWork{ID: uuid.New(), LocationID: location.ID, CurrentLocationID: &location.ID, SourceRootID: root.ID, ConfiguredPath: root.ConfiguredPath, InventoryPath: root.ConfiguredPath, RelativePath: location.RelativePath, SizeBytes: 10, Mtime: stamp, OriginScanOperationID: older.ID}
	if _, err := db.NewInsert().Model(&work).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	step := SourceAnalysisStep{WorkID: work.ID, Step: string(SourceStepProbe), State: "pending"}
	if _, err := db.NewInsert().Model(&step).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	scan := publishTestScan(t, ctx, db, root.ID)
	inventory.SetRiverInserter(failingRootWakeInserter{client})
	err = inventory.FinishSourceScanDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "failed", "failed", "scan failed")
	if !errors.Is(err, errRootWakeInsert) {
		t.Fatalf("finish with failed wake = %v", err)
	}
	var state string
	if err := db.NewRaw(`SELECT state FROM operation WHERE id=?`, scan.ID).Scan(ctx, &state); err != nil || state != "running" {
		t.Fatalf("state after rollback = %q, %v", state, err)
	}
	inventory.SetRiverInserter(client)
	if err := inventory.FinishSourceScanDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "failed", "failed", "scan failed"); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND queue='pipeline-dispatch' AND args->>'root_id'=?`, SourceAnalysisRootWakeJobKind, root.ID.String()).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("root wake count = %d, %v", count, err)
	}

	for _, mode := range []string{"success", "recovery"} {
		t.Run(mode, func(t *testing.T) {
			scan := publishTestScan(t, ctx, db, root.ID)
			if _, err := db.NewUpdate().Model((*SourceRoot)(nil)).Set("last_applied_operation_id=?", scan.ID).Where("id=?", root.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			inventory.SetRiverInserter(failingRootWakeInserter{client})
			manager := NewSetupManagerRepository(db)
			manager.SetRiverInserter(failingRootWakeInserter{client})
			finish := func() error {
				if mode == "success" {
					return inventory.FinishSourceScanDeliveryWithAnalysis(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "completed", client)
				}
				_, err := manager.FinishRecoveredSourceScanWithMatchingReconcileEvent(ctx, scan.ID, scan.Attempt, "completed")
				return err
			}
			if err := finish(); !errors.Is(err, errRootWakeInsert) {
				t.Fatalf("finish with failed wake = %v", err)
			}
			if err := db.NewRaw(`SELECT state FROM operation WHERE id=?`, scan.ID).Scan(ctx, &state); err != nil || state != "running" {
				t.Fatalf("state after rollback = %q, %v", state, err)
			}
			inventory.SetRiverInserter(client)
			manager.SetRiverInserter(client)
			if err := finish(); err != nil {
				t.Fatal(err)
			}
			count++
			var got int
			if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'root_id'=?`, SourceAnalysisRootWakeJobKind, root.ID.String()).Scan(ctx, &got); err != nil || got != count {
				t.Fatalf("wake count = %d, want %d: %v", got, count, err)
			}
		})
	}
}
