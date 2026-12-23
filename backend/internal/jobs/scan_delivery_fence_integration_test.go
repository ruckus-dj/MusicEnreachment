//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestSourceScanDeliveryFencePreservesCurrentRetryPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	manager := persistence.NewSetupManagerRepository(database)
	inventory := persistence.NewSourceInventoryRepository(database)
	settingStore := persistence.NewSettingsRepository(database)
	toolsRoot := t.TempDir()
	setRuntimeRoots(t, ctx, settingStore, toolsRoot)
	root := &persistence.SourceRoot{ID: uuid.New(), ConfiguredPath: t.TempDir(), DisplayName: "Music", ProcessingMode: "in_place"}
	if err := inventory.CreateSourceRoot(ctx, root); err != nil {
		t.Fatal(err)
	}
	snapshot := service.ScanSourceSnapshot{SchemaVersion: service.SourceScanSnapshotVersion, SourceRootID: root.ID}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	operation := &persistence.Operation{ID: uuid.New(), Kind: service.SourceScanOperationKind, State: "queued",
		Stage: service.SourceScanStageQueued, InputSnapshot: raw, TargetSourceRootID: &root.ID, Attempt: 2,
		RiverJobID: int64Pointer(202)}
	if err := manager.CreateOperation(ctx, operation); err != nil {
		t.Fatal(err)
	}
	seedInterruptedScanCandidates(t, ctx, database, operation.ID, persistence.SourceScanCandidateInput{
		RelativePath: "new-attempt.flac", SizeBytes: 17, Mtime: time.Now().UTC(),
	})
	// A's failure arrives after the durable operation has moved to attempt/job B.
	worker := NewSourceScanWorker(scanDispatchRepository{manager, inventory})
	oldDelivery := &river.Job[service.ScanSourceJobArgs]{
		JobRow: &rivertype.JobRow{ID: 101}, Args: service.ScanSourceJobArgs{OperationID: operation.ID},
	}
	err = worker.Work(ctx, oldDelivery)
	if !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("old River delivery Work error = %v, want ErrSourceAnalysisStale", err)
	}
	err = inventory.FinishSourceScanDelivery(ctx, operation.ID, 1, 101, "failed", "traversing", "safe failure")
	if !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("stale delivery finish error = %v, want ErrSourceAnalysisStale", err)
	}
	var current persistence.Operation
	if err := database.NewRaw("SELECT * FROM operation WHERE id = ?", operation.ID).Scan(ctx, &current); err != nil {
		t.Fatal(err)
	}
	if current.State != "queued" || current.Attempt != 2 || current.RiverJobID == nil || *current.RiverJobID != 202 {
		t.Fatalf("current attempt was changed by stale finish: %+v", current)
	}
	requireScanDispatchCandidates(t, ctx, database, operation.ID, 1)
}

func TestHistoricalSourceScanRetryUsesCurrentGenerationPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	databaseURL := testpostgres.URL(t, database)
	ctx := context.Background()
	manager := persistence.NewSetupManagerRepository(database)
	inventory := persistence.NewSourceInventoryRepository(database)
	settingsRepository := persistence.NewSettingsRepository(database)
	toolsRoot := t.TempDir()
	setRuntimeRoots(t, ctx, settingsRepository, toolsRoot)
	writeScanDispatchFFmpeg(t, ctx, database, settingsRepository, toolsRoot)
	root := &persistence.SourceRoot{ID: uuid.New(), ConfiguredPath: t.TempDir(), DisplayName: "Music", ProcessingMode: "in_place"}
	if err := inventory.CreateSourceRoot(ctx, root); err != nil {
		t.Fatal(err)
	}
	// A failed historical attempt retains only its root identity.
	if _, err := database.NewRaw("UPDATE source_root SET scan_generation = 1 WHERE id = ?", root.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot := service.ScanSourceSnapshot{SchemaVersion: service.SourceScanSnapshotVersion, SourceRootID: root.ID}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	finished := time.Now().UTC()
	safeFailure := "safe scan failure"
	operation := &persistence.Operation{ID: uuid.New(), Kind: service.SourceScanOperationKind, State: "failed", Stage: "traversing",
		InputSnapshot: raw, TargetSourceRootID: &root.ID, Attempt: 1, FinishedAt: &finished, SafeError: &safeFailure}
	var originalJobID int64
	if err := database.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,finalized_at)
		VALUES (?, jsonb_build_object('operation_id', ?::text), 'discarded', ?, 1, now()) RETURNING id`,
		service.SourceScanJobKind, operation.ID.String(), service.SourceScanQueue).Scan(ctx, &originalJobID); err != nil {
		t.Fatal(err)
	}
	operation.RiverJobID = &originalJobID
	if err := manager.CreateOperation(ctx, operation); err != nil {
		t.Fatal(err)
	}
	// A later successful scan B publishes the same path and advances the root to
	// generation 2 before historical A is retried.
	b := &persistence.Operation{ID: uuid.New(), Kind: service.SourceScanOperationKind, State: "running", Stage: "traversing",
		InputSnapshot: raw, TargetSourceRootID: &root.ID, Attempt: 1, RiverJobID: int64Pointer(303)}
	if err := manager.CreateOperation(ctx, b); err != nil {
		t.Fatal(err)
	}
	batch := []persistence.SourceScanCandidateInput{{RelativePath: "current.flac", SizeBytes: 22, Mtime: time.Now().UTC()}}
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, b.ID, b.Attempt, originalJobID, batch); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("wrong job appended scan candidates: %v", err)
	}
	requireScanDispatchCandidates(t, ctx, database, b.ID, 0)
	if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, b.ID, b.Attempt, *b.RiverJobID, batch); err != nil {
		t.Fatal(err)
	}
	if err := inventory.ApplySourceEnumeration(ctx, persistence.SourceEnumerationApply{OperationID: b.ID, ExpectedAttempt: 1, ExpectedJobID: 303,
		ExpectedConfiguredPath: root.ConfiguredPath}); err != nil {
		t.Fatalf("apply successful scan B: %v", err)
	}
	if err := inventory.FinishSourceScanDelivery(ctx, b.ID, 1, 303, "succeeded", "succeeded", ""); err != nil {
		t.Fatal(err)
	}
	worker := NewSourceScanWorker(scanDispatchRepository{manager, inventory})
	client, listenerPool := startScanDispatchRiver(t, databaseURL, database, worker)
	defer listenerPool.Close()
	defer stopRiverClient(t, client)
	operations := service.NewOperationsWithRiver(manager, client)
	retried, err := operations.Retry(ctx, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	var refreshed service.ScanSourceSnapshot
	if err := json.Unmarshal(retried.InputSnapshot, &refreshed); err != nil {
		t.Fatal(err)
	}
	if refreshed.SourceRootID != root.ID || refreshed.SchemaVersion != service.SourceScanSnapshotVersion {
		t.Fatalf("refreshed retry snapshot = %+v, want minimal root identity", refreshed)
	}
	if retried.Attempt != 2 || retried.RiverJobID == nil || *retried.RiverJobID != originalJobID || retried.State != "queued" {
		t.Fatalf("retry record = %+v, want queued attempt 2 with its original River job %d", retried, originalJobID)
	}
	job, err := client.JobGet(ctx, *retried.RiverJobID)
	if err != nil || job.Queue != service.SourceScanQueue {
		t.Fatalf("retry River job = %+v, %v; want queue %q", job, err, service.SourceScanQueue)
	}
}
