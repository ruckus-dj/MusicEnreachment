//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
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
	root := publishTestRoot(t, ctx, db)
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
	location := SourceLocation{SourceFile: domain.SourceFile{ID: uuid.New(), SourceRootID: root.ID, RelativePath: "older.flac", SizeBytes: 10, Mtime: stamp, LastSeenScanGeneration: 1, ProbeStatus: SourceProbeStatusAudio}}
	if _, err := db.NewInsert().Model(&location).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	work := SourceAnalysisWork{ID: uuid.New(), LocationID: location.ID, CurrentLocationID: &location.ID, SourceRootID: root.ID, ConfiguredPath: root.ConfiguredPath, InventoryPath: root.ConfiguredPath, RelativePath: location.RelativePath, SizeBytes: 10, Mtime: stamp, OriginScanOperationID: older.ID}
	if _, err := db.NewInsert().Model(&work).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	step := SourceAnalysisStep{WorkID: work.ID, Step: string(SourceStepSHA256), State: "pending"}
	if _, err := db.NewInsert().Model(&step).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	// Before SHA, a manual member identifies the current file version.
	// Removing its originating scan must preserve that version and decision.
	groupID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group(id,manual,revision) VALUES (?,true,'manual')`, groupID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group_member(group_id,variant_id,ready) VALUES (?,uuid_send(?::uuid),false)`, groupID, work.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group_member_location(group_id,variant_id,source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
 SELECT ?,uuid_send(id),source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime FROM source_analysis_work WHERE id=?`, groupID, work.ID); err != nil {
		t.Fatal(err)
	}
	if err := NewSetupManagerRepository(db).DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id=?`, older.ID).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("origin scan retained: %d, %v", count, err)
	}
	groups, err := NewIncomingGroupingRepository(db).List(ctx)
	if err != nil || len(groups) != 1 || groups[0].ID != groupID || !groups[0].Manual || groups[0].Revision != "manual" || len(groups[0].Locations) != 1 || groups[0].Locations[0].WorkID != work.ID || groups[0].Locations[0].VariantID != domain.ProvisionalMember(work.ID) {
		t.Fatalf("provisional manual group after cleanup: %+v, %v", groups, err)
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
			if err := recordSourceScanApply(ctx, db, root.ID, root.ScanGeneration, scan.ID); err != nil {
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

func publishTestRoot(t *testing.T, ctx context.Context, db *bun.DB) *SourceRoot {
	t.Helper()
	path := t.TempDir()
	repository := NewSourceInventoryRepository(db)
	root := &SourceRoot{ID: uuid.New(), ConfiguredPath: path, DisplayName: "publish test", ProcessingMode: "in_place", Status: SourceRootStatusAvailable}
	if err := repository.CreateSourceRoot(ctx, root); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewUpdate().Model((*SourceRoot)(nil)).Set("inventory_path=?", path).Set("scan_generation=?", 1).Where("id=?", root.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	root.InventoryPath = &root.ConfiguredPath
	root.ScanGeneration = 1
	return root
}

func publishTestScan(t *testing.T, ctx context.Context, db *bun.DB, rootID uuid.UUID) *Operation {
	t.Helper()
	root, err := NewSourceInventoryRepository(db).GetSourceRoot(ctx, rootID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(sourceScanSnapshot{
		SchemaVersion: SourceScanSnapshotVersion, SourceRootID: root.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID := time.Now().UnixNano()
	op := &Operation{ID: uuid.New(), Kind: "scan_source", State: "running", Stage: "scan", InputSnapshot: snapshot, TargetSourceRootID: &rootID, Attempt: 1, RiverJobID: &jobID}
	if _, err := db.NewInsert().Model(op).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	return op
}

func finishPublishTestScan(t *testing.T, ctx context.Context, db *bun.DB, scan *Operation) {
	t.Helper()
	if err := NewSourceInventoryRepository(db).FinishSourceScanDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "succeeded", "completed", ""); err != nil {
		t.Fatalf("finish fixture source scan: %v", err)
	}
}
