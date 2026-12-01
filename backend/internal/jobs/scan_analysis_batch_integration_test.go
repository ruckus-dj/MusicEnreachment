//go:build integration

package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
)

func TestSourceScanQueuesLargeAnalysisBatchPostgreSQL(t *testing.T) {
	const files = 1201
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	store := persistence.NewSettingsRepository(db)
	registry := settings.New(store, nil)
	if err := registry.CompleteSetup(ctx); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetSHA256Enabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	platform := settings.PlatformState{Platform: settings.CurrentPlatform()}
	setup := persistence.NewSetupManagerRepository(db)
	inventory := persistence.NewSourceInventoryRepository(db)
	roots := service.NewSourceRoots(inventory, registry)
	source := t.TempDir()
	for i := range files {
		name := filepath.Join(source, fmt.Sprintf("track-%04d.flac", i))
		if err := os.WriteFile(name, []byte("inventory fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := roots.Create(ctx, "Large inventory", source, "in_place")
	if err != nil {
		t.Fatal(err)
	}

	// Insert-only River client: no analysis workers or periodic recovery can
	// help queue these jobs. The fixture also has no active tool installations.
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	worker := NewSourceScanWorker(
		scanDispatchRepository{SetupManagerRepository: setup, SourceInventoryRepository: inventory},
		service.NewOperations(setup),
		roots,
		registry,
		platform,
	)
	scans := service.NewSourceScanOperations(inventory, roots, registry, platform, client)
	first, err := scans.Start(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	run := func(operation *persistence.Operation, budget time.Duration) (time.Duration, error) {
		job, err := client.JobGet(ctx, *operation.RiverJobID)
		if err != nil {
			t.Fatal(err)
		}
		deliveryCtx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		start := time.Now()
		err = worker.Work(deliveryCtx, &river.Job[service.ScanSourceJobArgs]{
			JobRow: job,
			Args:   service.ScanSourceJobArgs{OperationID: operation.ID},
		})
		return time.Since(start), err
	}
	assertCount := func(want int, query string, args ...any) {
		t.Helper()
		var got int
		if err := db.NewRaw(query, args...).Scan(ctx, &got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("count = %d, want %d (%s)", got, want, query)
		}
	}
	const countJobs = `SELECT count(*) FROM river_job WHERE kind=? AND queue=?`

	worker.SetAnalysisBatchInserter(failingScanBatchInsert{client})
	if _, err := run(first, time.Minute); !errors.Is(err, errScanBatchInsert) {
		t.Fatalf("work with injected queue failure = %v, want %v", err, errScanBatchInsert)
	}
	if operation := readScanDispatchOperation(t, ctx, setup, first.ID); operation.State != "running" {
		t.Fatalf("scan state after queue rollback = %s, want running", operation.State)
	}
	requireScanDispatchGeneration(t, ctx, inventory, root.ID, 1)
	assertCount(0, countJobs, service.SourceAnalysisJobKind, service.SourceAnalysisQueue)
	assertCount(0, `SELECT count(*) FROM operation WHERE kind=?`, service.SourceAnalysisOperationKind)
	assertCount(files*4, `SELECT count(*) FROM source_analysis_step WHERE state='pending'`)

	worker.SetAnalysisBatchInserter(client)
	// Simulate another analysis mutating digest results. The direct handoff
	// must finish while its global lock is still held. Give the 1201-file
	// fixture the same delivery budget as the other runs on busy CI hosts.
	digestMutation, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = digestMutation.Rollback() }()
	if _, err := digestMutation.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, 4)`, 0x4d545256); err != nil {
		t.Fatal(err)
	}
	elapsed, err := run(first, time.Minute)
	if err != nil {
		t.Fatalf("recover scan handoff: %v", err)
	}
	if err := digestMutation.Rollback(); err != nil {
		t.Fatal(err)
	}
	t.Logf("queued %d files in %s from the applied scan", files, elapsed)
	assertOperationStage(t, ctx, setup, first.ID, "succeeded", scanSucceededStage)
	requireScanDispatchGeneration(t, ctx, inventory, root.ID, 1)
	assertCount(files, countJobs, service.SourceAnalysisJobKind, service.SourceAnalysisQueue)
	assertCount(files, `SELECT count(DISTINCT hold.work_id)
		FROM operation_source_work_hold hold
		JOIN operation op ON op.id=hold.operation_id AND op.kind=? AND op.state='queued'
		JOIN river_job job ON job.id=op.river_job_id AND job.args->>'operation_id'=op.id::text
			AND job.kind=? AND job.queue=?`, service.SourceAnalysisOperationKind, service.SourceAnalysisJobKind, service.SourceAnalysisQueue)
	assertCount(files*4, `SELECT count(*) FROM source_analysis_step step
		JOIN scan_pipeline_analysis link ON link.work_id=step.work_id AND link.step=step.step
			AND link.operation_id=step.execution_operation_id AND link.outcome IS NULL
		JOIN operation op ON op.id=step.execution_operation_id AND op.river_job_id=step.execution_job_id
			AND op.attempt=step.execution_operation_attempt
		WHERE link.scan_operation_id=? AND step.state='queued'`, first.ID)
	assertCount(0, `SELECT count(*) FROM operation_tool_read_hold`)

	if _, err := run(first, time.Minute); err != nil {
		t.Fatalf("duplicate scan delivery: %v", err)
	}
	assertCount(files, countJobs, service.SourceAnalysisJobKind, service.SourceAnalysisQueue)
	assertCount(files, `SELECT count(*) FROM source_analysis_work`)

	// Use another root to test terminal-job recovery and rescan independently of the large
	// root's live analysis operations, which deliberately have no consumer.
	smallDirectory := t.TempDir()
	smallContents := []byte("new fixture")
	if err := os.WriteFile(filepath.Join(smallDirectory, "new.flac"), smallContents, 0o600); err != nil {
		t.Fatal(err)
	}
	smallRoot, err := roots.Create(ctx, "Handoff recovery", smallDirectory, "in_place")
	if err != nil {
		t.Fatal(err)
	}
	interrupted, err := scans.Start(ctx, smallRoot.ID)
	if err != nil {
		t.Fatal(err)
	}
	worker.SetAnalysisBatchInserter(failingScanBatchInsert{client})
	if _, err := run(interrupted, time.Minute); !errors.Is(err, errScanBatchInsert) {
		t.Fatalf("work before terminal-job recovery = %v, want %v", err, errScanBatchInsert)
	}
	setup.SetRiverInserter(client)
	sourceAnalysis := service.NewSourceAnalysisOperations(
		analysisDispatchRepository{SetupManagerRepository: setup, SourceInventoryRepository: inventory},
		registry, registry, platform, client,
	)
	recovery := NewSourceAnalysisPendingDispatchWorker(sourceAnalysis).WithTerminalScanRecovery(setup)
	if err := recovery.Work(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if operation := readScanDispatchOperation(t, ctx, setup, interrupted.ID); operation.State != "running" {
		t.Fatalf("recovery stole a retryable scan; state = %s", operation.State)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded', finalized_at=now() WHERE id=?`, *interrupted.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := recovery.Work(ctx, nil); err != nil {
		t.Fatalf("recover discarded scan handoff: %v", err)
	}
	assertOperationStage(t, ctx, setup, interrupted.ID, "succeeded", scanSucceededStage)
	assertCount(files+1, countJobs, service.SourceAnalysisJobKind, service.SourceAnalysisQueue)

	var analysis persistence.Operation
	if err := db.NewSelect().Model(&analysis).
		Where("kind=? AND target_source_root_id=? AND state='queued'", service.SourceAnalysisOperationKind, smallRoot.ID).
		Scan(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := client.JobGet(ctx, *analysis.RiverJobID)
	if err != nil {
		t.Fatal(err)
	}
	analysisWorker := NewSourceAnalysisWorker(
		analysisDispatchRepository{SetupManagerRepository: setup, SourceInventoryRepository: inventory},
		service.NewOperations(setup), registry, registry, platform,
	).WithInputPreparer(service.NewSourceAnalysisInputPreparer(
		inventory, persistence.NewSourceAnalysisArtifactRepository(db), registry, nil, nil,
	))
	analysisJob := &river.Job[service.SourceAnalysisJobArgs]{
		JobRow: job, Args: service.SourceAnalysisJobArgs{OperationID: analysis.ID},
	}
	move := &persistence.Operation{
		ID: uuid.New(), Kind: "move_tools_root", State: "queued", Stage: "queued",
		InputSnapshot: []byte(`{"schema_version":1,"old_root":"/tools","new_root":"/other-tools"}`),
	}
	if err := setup.CreateOperation(ctx, move); err != nil {
		t.Fatal(err)
	}
	var snooze *river.JobSnoozeError
	if err := analysisWorker.Work(ctx, analysisJob); !errors.As(err, &snooze) {
		t.Fatalf("analysis during tools move = %v, want snooze", err)
	}
	assertOperationStage(t, ctx, setup, analysis.ID, "queued", service.SourceAnalysisStageQueued)
	if _, err := db.ExecContext(ctx, `DELETE FROM operation WHERE id=?`, move.ID); err != nil {
		t.Fatal(err)
	}
	if err := analysisWorker.Work(ctx, analysisJob); err != nil {
		t.Fatalf("analysis with missing tool settings: %v", err)
	}
	var workID, shaVariantID uuid.UUID
	if err := db.NewRaw(`SELECT work.id, step.success_sha_variant_id FROM source_analysis_step step
		JOIN source_analysis_work work ON work.id=step.work_id
		WHERE work.source_root_id=? AND step.step='sha256' AND step.state='succeeded'`, smallRoot.ID).
		Scan(ctx, &workID, &shaVariantID); err != nil {
		t.Fatalf("read successful analysis result before rescan: %v", err)
	}

	worker.SetAnalysisBatchInserter(client)
	unchanged, err := scans.Start(ctx, smallRoot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(unchanged, time.Minute); err != nil {
		t.Fatalf("unchanged scan: %v", err)
	}
	assertOperationStage(t, ctx, setup, unchanged.ID, "succeeded", scanSucceededStage)
	requireScanDispatchGeneration(t, ctx, inventory, smallRoot.ID, 2)
	assertCount(files+1, countJobs, service.SourceAnalysisJobKind, service.SourceAnalysisQueue)
	assertCount(1, `SELECT count(*) FROM source_analysis_work WHERE source_root_id=?`, smallRoot.ID)
	digest := sha256.Sum256(smallContents)
	assertCount(1, `SELECT count(*) FROM source_analysis_step step
		JOIN source_analysis_work work ON work.id=step.work_id
		JOIN source_location location ON location.id=work.current_location_id
		JOIN media_variant variant ON variant.id=step.success_sha_variant_id AND variant.id=location.media_variant_id
		WHERE work.id=? AND location.source_root_id=? AND step.step='sha256' AND step.state='succeeded'
			AND variant.id=? AND variant.source_sha256=?`, workID, smallRoot.ID, shaVariantID, digest[:])
}

var errScanBatchInsert = errors.New("injected scan analysis insert failure")

type failingScanBatchInsert struct {
	persistence.RiverBatchInserter
}

func (inserter failingScanBatchInsert) InsertManyTx(
	ctx context.Context,
	tx *sql.Tx,
	params []river.InsertManyParams,
) ([]*rivertype.JobInsertResult, error) {
	if _, err := inserter.RiverBatchInserter.InsertManyTx(ctx, tx, params); err != nil {
		return nil, err
	}
	return nil, errScanBatchInsert
}
