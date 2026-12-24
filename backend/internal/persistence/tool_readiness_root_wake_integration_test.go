//go:build integration

package persistence

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestToolsMoveFinishingWakesPendingRootsAtomically(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	root := publishTestRoot(t, ctx, db)
	scan := publishTestScan(t, ctx, db, root.ID)
	finishPublishTestScan(t, ctx, db, scan)
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	location := SourceLocation{SourceFile: domain.SourceFile{ID: uuid.New(), SourceRootID: root.ID, RelativePath: "audio.flac", SizeBytes: 10, Mtime: stamp, LastSeenScanGeneration: 1, ProbeStatus: SourceProbeStatusAudio}}
	if _, err := db.NewInsert().Model(&location).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	work := SourceAnalysisWork{ID: uuid.New(), LocationID: location.ID, CurrentLocationID: &location.ID, SourceRootID: root.ID, ConfiguredPath: root.ConfiguredPath, InventoryPath: root.ConfiguredPath, RelativePath: location.RelativePath, SizeBytes: 10, Mtime: stamp, OriginScanOperationID: scan.ID}
	if _, err := db.NewInsert().Model(&work).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	step := SourceAnalysisStep{WorkID: work.ID, Step: string(SourceStepProbe), State: "pending"}
	if _, err := db.NewInsert().Model(&step).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	move := Operation{ID: uuid.New(), Kind: "move_tools_root", State: "running", Stage: "switched", InputSnapshot: json.RawMessage(`{}`), Attempt: 1}
	if _, err := db.NewInsert().Model(&move).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	manager := NewSetupManagerRepository(db)
	manager.SetRiverInserter(failingRootWakeInserter{client})
	if err := manager.FinishToolsRootMove(ctx, move.ID); !errors.Is(err, errRootWakeInsert) {
		t.Fatalf("finish with failed wake: %v", err)
	}
	var state string
	if err := db.NewRaw("SELECT state FROM operation WHERE id=?", move.ID).Scan(ctx, &state); err != nil || state != "running" {
		t.Fatalf("state after rollback = %q, %v", state, err)
	}
	manager.SetRiverInserter(client)
	if err := manager.FinishToolsRootMove(ctx, move.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.NewRaw("SELECT count(*) FROM river_job WHERE kind=? AND args->>'root_id'=?", SourceAnalysisRootWakeJobKind, root.ID.String()).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("wake count = %d, %v", count, err)
	}
	move.ID = uuid.New()
	move.State, move.Stage = "running", "copy"
	move.FinishedAt = nil
	if _, err := db.NewInsert().Model(&move).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	manager.SetRiverInserter(failingRootWakeInserter{client})
	fail := func() error {
		return manager.TransitionOperation(ctx, move.ID, func(operation *Operation) error {
			operation.State = "failed"
			safe := "move failed"
			now := time.Now().UTC()
			operation.SafeError, operation.FinishedAt = &safe, &now
			return nil
		})
	}
	if err := fail(); !errors.Is(err, errRootWakeInsert) {
		t.Fatalf("fail move with failed wake: %v", err)
	}
	if err := db.NewRaw("SELECT state FROM operation WHERE id=?", move.ID).Scan(ctx, &state); err != nil || state != "running" {
		t.Fatalf("failed move state after rollback = %q, %v", state, err)
	}
	manager.SetRiverInserter(client)
	if err := fail(); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw("SELECT count(*) FROM river_job WHERE kind=? AND args->>'root_id'=?", SourceAnalysisRootWakeJobKind, root.ID.String()).Scan(ctx, &count); err != nil || count != 2 {
		t.Fatalf("wake count after failed move = %d, %v", count, err)
	}
}
