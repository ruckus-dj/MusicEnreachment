//go:build integration

package service_test

import (
	"context"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/analysisstore"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Check the normalized claim and its replacement against actual River rows.
func TestSourceAnalysisRetryStepEnqueuesNormalizedWorkWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := testpostgres.OpenMigratedWithRiver(t)
	client := openSourceScanRiver(t, database)
	registry := settings.New(persistence.NewSettingsRepository(database), nil)
	if err := registry.CompleteSetup(ctx); err != nil {
		t.Fatalf("complete setup: %v", err)
	}
	inventory := persistence.NewSourceInventoryRepository(database)
	setup := persistence.NewSetupManagerRepository(database)
	platform := settings.PlatformState{Platform: settings.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}}
	root := &persistence.SourceRoot{ConfiguredPath: "/srv/analysis-start", DisplayName: "Music", ProcessingMode: "in_place"}
	if err := inventory.CreateSourceRoot(ctx, root); err != nil {
		t.Fatalf("create the analysis root: %v", err)
	}
	location := persistence.SourceLocation{SourceFile: domain.SourceFile{
		ID: uuid.New(), SourceRootID: root.ID, RelativePath: "album/track.flac",
		SizeBytes: 2048, Mtime: time.Now().UTC().Truncate(time.Microsecond),
		LastSeenScanGeneration: 1, ProbeStatus: persistence.SourceProbeStatusAudio,
	}}
	if _, err := database.NewInsert().Model(&location).Exec(ctx); err != nil {
		t.Fatalf("insert the analysis location: %v", err)
	}
	establishAnalysisStartInventory(t, ctx, database, root)
	failed := "previous digest failure"
	work := &persistence.SourceAnalysisWork{
		ID: uuid.New(), LocationID: location.ID, SourceRootID: root.ID,
		ConfiguredPath: root.ConfiguredPath, InventoryPath: *root.InventoryPath,
		RelativePath: location.RelativePath, SizeBytes: location.SizeBytes, Mtime: location.Mtime,
		OriginScanOperationID: uuid.New(),
	}
	if err := inventory.StoreSourceAnalysisWork(ctx, work, []persistence.SourceAnalysisStepInput{{
		Step: persistence.SourceStepSHA256, State: "failed", SafeError: &failed,
	}}); err != nil {
		t.Fatalf("store current analysis work: %v", err)
	}
	starter := service.NewSourceAnalysisOperations(analysisstore.NewSourceAnalysisStartStore(database), registry, registry, platform, client)
	operation, err := starter.RetryStep(ctx, service.SourceAnalysisStepRequest{
		RootID: root.ID, LocationID: location.ID, Step: persistence.SourceStepSHA256,
		ExpectedSizeBytes: location.SizeBytes, ExpectedMtime: location.Mtime,
	})
	if err != nil {
		t.Fatalf("retry the failed SHA step: %v", err)
	}
	if operation.State != "queued" || operation.SourceAnalysisMode != persistence.SourceAnalysisModeSingleStep ||
		operation.TargetWorkID == nil || *operation.TargetWorkID != work.ID || operation.TargetStep == nil ||
		*operation.TargetStep != string(persistence.SourceStepSHA256) || operation.ToolsReadRequired || operation.RiverJobID == nil {
		t.Fatalf("retry operation = %+v, want a queued tool-free SHA step", operation)
	}
	stored, err := setup.GetOperation(ctx, operation.ID)
	if err != nil {
		t.Fatalf("read the stored operation: %v", err)
	}
	if stored.Attempt != 1 || stored.SourceAnalysisMode != persistence.SourceAnalysisModeSingleStep || stored.ToolsReadRequired {
		t.Fatalf("stored operation = %+v, want normalized step admission", stored)
	}
	snapshot, err := persistence.DecodeSourceAnalysisOperationSnapshot(stored.InputSnapshot)
	if err != nil {
		t.Fatalf("decode normalized snapshot: %v", err)
	}
	want := persistence.SourceAnalysisOperationSnapshot{
		SchemaVersion: persistence.SourceAnalysisOperationSnapshotVersion,
		Mode:          persistence.SourceAnalysisModeSingleStep, WorkIDs: []uuid.UUID{work.ID},
		TargetWorkID: &work.ID, TargetStep: stored.TargetStep,
		RerunTarget: new(false),
	}
	if !reflect.DeepEqual(snapshot, want) {
		t.Fatalf("stored snapshot = %+v, want %+v", snapshot, want)
	}
	var queued int
	if err := database.NewRaw(`SELECT count(*) FROM source_analysis_step WHERE work_id=? AND step='sha256' AND state='queued' AND execution_operation_id=?`, work.ID, operation.ID).Scan(ctx, &queued); err != nil {
		t.Fatalf("read claimed step: %v", err)
	}
	if queued != 1 {
		t.Fatalf("queued target step count = %d, want 1", queued)
	}

	// Simulate pruning the failed delivery and verify the same work is reclaimed.
	if err := inventory.SettleNormalizedSourceAnalysisOperation(ctx, operation.ID, "failed", "applying", "Digest could not be calculated."); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *operation.RiverJobID); err != nil {
		t.Fatal(err)
	}
	retried, err := starter.RetryOperation(ctx, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retried.ID != operation.ID || retried.Attempt != operation.Attempt+1 || retried.RiverJobID == nil ||
		*retried.RiverJobID == *operation.RiverJobID || retried.TargetWorkID == nil || *retried.TargetWorkID != work.ID {
		t.Fatalf("retry did not keep the work and replace only its delivery: %+v", retried)
	}
	var selected int
	if err := database.NewRaw(`SELECT count(*) FROM source_analysis_step WHERE work_id=? AND step='sha256'
		AND state='queued' AND execution_operation_id=? AND execution_operation_attempt=? AND execution_job_id=?`,
		work.ID, retried.ID, retried.Attempt, retried.RiverJobID).Scan(ctx, &selected); err != nil || selected != 1 {
		t.Fatalf("replacement retry selected %d steps: %v", selected, err)
	}
}

func establishAnalysisStartInventory(t *testing.T, ctx context.Context, database *bun.DB, root *persistence.SourceRoot) {
	t.Helper()
	if _, err := database.NewUpdate().Model((*persistence.SourceRoot)(nil)).
		Set("scan_generation = 1").Set("inventory_path = ?", root.ConfiguredPath).
		Set("last_successful_scan_at = now()").Set("status = ?", persistence.SourceRootStatusAvailable).
		Where("id = ?", root.ID).Exec(ctx); err != nil {
		t.Fatalf("establish the inventory of %s: %v", root.ConfiguredPath, err)
	}
	root.ScanGeneration = 1
	inventoryPath := root.ConfiguredPath
	root.InventoryPath = &inventoryPath
}
