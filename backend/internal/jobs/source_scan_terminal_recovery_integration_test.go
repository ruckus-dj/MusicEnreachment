//go:build integration

package jobs

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestSourceScanTerminalRecoveryListenerPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := InstallRiverTerminalTrigger(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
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
	setup.SetRiverInserter(client)
	inventory := persistence.NewSourceInventoryRepository(db)
	roots := service.NewSourceRoots(inventory, registry)
	scans := service.NewSourceScanOperations(inventory, roots, registry, platform, client)
	source := t.TempDir()
	writeScanDispatchFile(t, filepath.Join(source, "first.flac"), "first")
	root, err := roots.Create(ctx, "Recovery", source, "in_place")
	if err != nil {
		t.Fatal(err)
	}

	// A deleted never-started delivery should be replaced, not failed. The
	// replacement must still carry the same command and the old job is stale.
	unapplied, err := scans.Start(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldJobID := *unapplied.RiverJobID
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, oldJobID); err != nil {
		t.Fatal(err)
	}
	if err := setup.RecoverTerminalSourceScanJob(ctx, oldJobID); err != nil {
		t.Fatal(err)
	}
	rebound, err := setup.GetOperation(ctx, unapplied.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rebound.State != "queued" || rebound.Attempt != unapplied.Attempt+1 ||
		rebound.RiverJobID == nil || *rebound.RiverJobID == oldJobID {
		t.Fatalf("scan delivery was not rebound: %+v", rebound)
	}
	job, err := client.JobGet(ctx, *rebound.RiverJobID)
	if err != nil || job.Queue != service.SourceScanQueue || job.Kind != service.SourceScanJobKind {
		t.Fatalf("replacement job = %+v, %v", job, err)
	}
	unapplied = rebound

	// A terminal transition before subscription must be recovered by catch-up.
	appendScanRecoveryCandidates(t, ctx, inventory, unapplied.ID, scanRecoveryCandidates(t, source, "first.flac")...)
	before := readScanDispatchLocations(t, ctx, db, root.ID)
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded', finalized_at=now() WHERE id=?`, *unapplied.RiverJobID); err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	recovered := make(chan int64, 8)
	listenerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunRiverTerminalListener(listenerCtx, config, func(ctx context.Context, id int64) error {
			err := setup.RecoverTerminalSourceScanJob(ctx, id)
			if err == nil {
				recovered <- id
			}
			return err
		}, func(ctx context.Context) error {
			err := setup.RecoverTerminalSourceScanHandoffs(ctx)
			select {
			case ready <- err:
			default:
			}
			return err
		}, nil)
	}()
	defer func() { stop(); <-done }()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("listener catch-up timed out")
	}
	assertOperationState(t, ctx, setup, unapplied.ID, "failed")
	requireScanDispatchCandidates(t, ctx, db, unapplied.ID, 0)
	requireScanDispatchLocations(t, readScanDispatchLocations(t, ctx, db, root.ID), before)
	requireScanDispatchGeneration(t, ctx, inventory, root.ID, 0)

	// Fail the analysis handoff after enumeration has committed. No worker or
	// periodic dispatcher is started; only the terminal notification can recover.
	applied, err := scans.Start(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	worker := NewSourceScanWorker(scanDispatchRepository{SetupManagerRepository: setup, SourceInventoryRepository: inventory})
	worker.SetAnalysisBatchInserter(failingScanBatchInsert{client})
	job, err = client.JobGet(ctx, *applied.RiverJobID)
	if err != nil {
		t.Fatal(err)
	}
	err = worker.Work(ctx, &river.Job[service.ScanSourceJobArgs]{JobRow: job, Args: service.ScanSourceJobArgs{OperationID: applied.ID}})
	if !errors.Is(err, errScanBatchInsert) {
		t.Fatalf("interrupted handoff = %v, want injected error", err)
	}
	requireScanDispatchGeneration(t, ctx, inventory, root.ID, 1)
	installed := readScanDispatchLocations(t, ctx, db, root.ID)
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='retryable' WHERE id=?`, *applied.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := setup.RecoverTerminalSourceScanJob(ctx, *applied.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := setup.RecoverTerminalSourceScanHandoffs(ctx); err != nil {
		t.Fatal(err)
	}
	assertOperationState(t, ctx, setup, applied.ID, "running")

	// A stale terminal job is not the delivery currently fenced by the operation.
	stale, err := client.Insert(ctx, service.ScanSourceJobArgs{OperationID: applied.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded', finalized_at=now() WHERE id=?`, stale.Job.ID); err != nil {
		t.Fatal(err)
	}
	awaitTerminalRecovery(t, ctx, recovered, stale.Job.ID)
	assertOperationState(t, ctx, setup, applied.ID, "running")

	// A new file cannot be admitted unless recovery wrongly walks the source.
	writeScanDispatchFile(t, filepath.Join(source, "late.flac"), "late")
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state='discarded', finalized_at=now() WHERE id=$1`, *applied.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertOperationState(t, ctx, setup, applied.ID, "running")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	awaitTerminalRecovery(t, ctx, recovered, *applied.RiverJobID)
	assertOperationStage(t, ctx, setup, applied.ID, "succeeded", "succeeded")
	requireScanDispatchGeneration(t, ctx, inventory, root.ID, 1)
	requireScanDispatchLocations(t, readScanDispatchLocations(t, ctx, db, root.ID), installed)
	var works, jobs, steps int
	if err := db.NewRaw(`SELECT count(*) FROM source_analysis_work work
		JOIN source_location location ON location.id=work.location_id
		WHERE work.origin_scan_operation_id=? AND location.relative_path='first.flac'`, applied.ID).Scan(ctx, &works); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, service.SourceAnalysisJobKind).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM source_analysis_step step
		JOIN scan_pipeline_analysis link ON link.work_id=step.work_id AND link.step=step.step
			AND link.operation_id=step.execution_operation_id AND link.outcome IS NULL
		JOIN operation op ON op.id=step.execution_operation_id AND op.river_job_id=step.execution_job_id
			AND op.attempt=step.execution_operation_attempt
		WHERE link.scan_operation_id=? AND step.state='queued'`, applied.ID).Scan(ctx, &steps); err != nil {
		t.Fatal(err)
	}
	if works != 1 || jobs != 1 || steps != 4 {
		t.Fatalf("recovered analysis work/jobs/steps = %d/%d/%d, want 1/1/4", works, jobs, steps)
	}
}

func awaitTerminalRecovery(t *testing.T, ctx context.Context, events <-chan int64, id int64) {
	t.Helper()
	for {
		select {
		case got := <-events:
			if got == id {
				return
			}
		case <-ctx.Done():
			t.Fatalf("terminal recovery for job %d timed out: %v", id, ctx.Err())
		}
	}
}
