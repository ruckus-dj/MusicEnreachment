//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/analysisstore"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestPendingSourceAnalysisBatchesIndependentJobsWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	store := analysisstore.NewSourceAnalysisStartStore(db)
	root := createInventoryRoot(t, ctx, store.SourceInventoryRepository, mustFixturePath(t, t.TempDir()))
	establishInventory(t, ctx, db, root)
	installation := insertAnalysisInstallation(t, ctx, db, "pending-batch")
	setActiveAnalysisFFmpeg(t, ctx, db, installation)
	for _, name := range []string{"a.flac", "b.flac"} {
		path := filepath.Join(root.ConfiguredPath, name)
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		stat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		location := insertAnalysisLocation(t, ctx, db, root.ID, name, stat.Size(), stat.ModTime())
		steps := []persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}}
		if name == "b.flac" {
			steps = append(steps, persistence.SourceAnalysisStepInput{Step: persistence.SourceStepProbe, State: "pending"})
		}
		normalizedWork(t, ctx, store.SourceInventoryRepository, root, location, true, steps...)
	}
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.CompleteSetup(ctx); err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("batch insert deliberately interrupted")
	client := &pendingAnalysisRiver{Client: openScanEnqueueRiver(t, db), batchError: rejected}
	starter := service.NewSourceAnalysisOperations(store, registry, registry,
		settings.PlatformState{Platform: settings.Platform{GOOS: "darwin", GOARCH: "arm64"}}, client)
	if first, err := starter.AdmitPending(ctx, root.ID); first != nil || !errors.Is(err, rejected) {
		t.Fatalf("interrupted batch: got operation=%v, error=%v", first, err)
	}
	if jobs := analysisJobs(t, ctx, db); jobs != 0 {
		t.Fatalf("interrupted batch left %d River jobs", jobs)
	}
	var holds int
	if err := db.NewRaw(`SELECT count(*) FROM operation_source_work_hold`).Scan(ctx, &holds); err != nil || holds != 0 {
		t.Fatalf("interrupted batch left %d work holds: %v", holds, err)
	}
	client.batchError = nil
	first, err := starter.AdmitPending(ctx, root.ID)
	if err != nil || first == nil {
		t.Fatalf("retry pending batch: got operation=%v, error=%v", first, err)
	}
	var operations, transactions int
	if err := db.NewRaw(`SELECT count(*), count(DISTINCT xmin::text)
		FROM operation WHERE kind='analyze_source' AND target_source_root_id=? AND state='queued'`, root.ID).
		Scan(ctx, &operations, &transactions); err != nil {
		t.Fatal(err)
	}
	if operations != 2 || transactions != 1 {
		t.Fatalf("got %d independent operations in %d transactions, want 2 in 1", operations, transactions)
	}
	var queued int
	if err := db.NewRaw(`SELECT count(*) FROM source_analysis_step step
		JOIN operation_source_work_hold hold ON hold.work_id=step.work_id AND hold.operation_id=step.execution_operation_id
		JOIN operation op ON op.id=hold.operation_id AND op.attempt=step.execution_operation_attempt
		JOIN river_job job ON job.id=step.execution_job_id AND job.id=op.river_job_id
		WHERE op.target_source_root_id=? AND step.state='queued' AND job.args->>'operation_id'=op.id::text`, root.ID).
		Scan(ctx, &queued); err != nil || queued != 3 {
		t.Fatalf("got %d reserved steps with matching River jobs, want 3: %v", queued, err)
	}
	var pins int
	if err := db.NewRaw(`SELECT count(*) FROM operation_tool_read_hold WHERE installation_id=?`, installation).
		Scan(ctx, &pins); err != nil || pins != 1 {
		t.Fatalf("got %d tool holds, want one for the work needing probe: %v", pins, err)
	}
	if first, err := starter.AdmitPending(ctx, root.ID); err != nil || first != nil {
		t.Fatalf("replayed pending batch: got operation=%v, error=%v", first, err)
	}
	if jobs := analysisJobs(t, ctx, db); jobs != 2 {
		t.Fatalf("queued %d River jobs, want exactly 2", jobs)
	}

	// A caller that captured an ordinary request just before an earlier
	// admission committed must not duplicate it or suppress another file.
	busy := *first
	busy.ID, busy.RiverJobID = uuid.New(), nil
	location := insertAnalysisLocation(t, ctx, db, root.ID, "c.flac", 20, probeMtime())
	work := normalizedWork(t, ctx, store.SourceInventoryRepository, root, location, true,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"})
	independent := normalizedOperation(t, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, true, false, nil)
	admitted, err := store.CreateNormalizedSourceAnalysisOperationsAndEnqueue(ctx, []*persistence.Operation{&busy, independent}, client)
	if err != nil || len(admitted) != 1 || admitted[0].ID != independent.ID {
		t.Fatalf("busy version should not suppress independent admission: got %v, %v", admitted, err)
	}
	if jobs := analysisJobs(t, ctx, db); jobs != 3 {
		t.Fatalf("queued %d River jobs after a partial batch, want exactly 3", jobs)
	}
}

type pendingAnalysisRiver struct {
	*river.Client[*sql.Tx]
	batchError error
}

func (client *pendingAnalysisRiver) InsertManyTx(ctx context.Context, tx *sql.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	results, err := client.Client.InsertManyTx(ctx, tx, params)
	if err != nil {
		return nil, err
	}
	return results, client.batchError
}
