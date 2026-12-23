//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestSourceAnalysisArtifactCleanupWorkerPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("success without a River execution stamp", func(t *testing.T) {
		testSourceAnalysisArtifactCleanupWorkerPostgreSQL(t, false, false)
	})
	t.Run("missing staged version settles with its terminal diagnostic", func(t *testing.T) {
		testSourceAnalysisArtifactCleanupWorkerPostgreSQL(t, true, false)
	})
	t.Run("stale River execution cannot commit terminal failure", func(t *testing.T) {
		testSourceAnalysisArtifactCleanupWorkerPostgreSQL(t, true, true)
	})
}

func testSourceAnalysisArtifactCleanupWorkerPostgreSQL(t *testing.T, versionFailure, staleStamp bool) {
	t.Helper()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	riverClient := openCleanupWorkerRiver(t, db.DB)
	repository := persistence.NewSetupManagerRepository(db)
	repository.SetRiverInserter(persistence.NewWorkEnqueuer(db.DB, riverClient))
	settingsRepository := persistence.NewSettingsRepository(db)
	runtimeSettings := settings.New(settingsRepository, nil)
	outputRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtimeSettings.SetOutputDirectory(ctx, outputRoot, t.TempDir()); err != nil {
		t.Fatalf("set managed output directory: %v", err)
	}
	if err := settingsRepository.Set(ctx, settings.WorkDirectoryKey, outputRoot); err != nil {
		t.Fatalf("set managed work directory: %v", err)
	}

	rootID, locationID, workID, creatorID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	creatorJobID := int64(781204)
	rootPath := "/cleanup-worker/" + uuid.NewString()
	artifactIDs := make([]uuid.UUID, 3)
	allArtifactIDs := make([]uuid.UUID, 4)
	paths := make([]string, 4)
	wantRelativePaths := make(map[uuid.UUID]string, len(artifactIDs))
	for index := range allArtifactIDs {
		allArtifactIDs[index] = uuid.New()
		paths[index] = filepath.Join("analysis", "staging", rootID.String(), workID.String(), allArtifactIDs[index].String())
		// Only the last path lacks the source's required extension.
		if index < len(artifactIDs) {
			paths[index] += ".flac"
		}
		fullPath := filepath.Join(outputRoot, paths[index])
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatalf("create staged artifact directory: %v", err)
		}
		if err := os.WriteFile(fullPath, []byte("stage"), 0o600); err != nil {
			t.Fatalf("write staged artifact: %v", err)
		}
		if index < len(artifactIDs) {
			artifactIDs[index] = allArtifactIDs[index]
			wantRelativePaths[allArtifactIDs[index]] = filepath.ToSlash(paths[index])
		}
	}
	for _, queryArgs := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO source_root(id,configured_path,display_name,processing_mode) VALUES(?,?,?,'staged')`, []any{rootID, rootPath, "cleanup worker integration"}},
		{`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status) VALUES(?,?,'music/song.flac',5,now(),1,'audio')`, []any{locationID, rootID}},
		{`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,sha256_enabled,origin_scan_operation_id,current_location_id) VALUES(?,?,?,?,?,'music/song.flac',5,now(),true,?,?)`, []any{workID, locationID, rootID, rootPath, rootPath, uuid.New(), locationID}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,created_at,updated_at,finished_at) VALUES(?,'analyze_source','succeeded','complete','{}',1,?,now(),now(),now())`, []any{creatorID, creatorJobID}},
		{`INSERT INTO source_analysis_work_execution(work_id,operation_id,operation_attempt,job_id,processing_mode) VALUES(?,?,1,?,'staged')`, []any{workID, creatorID, creatorJobID}},
	} {
		if _, err := db.ExecContext(ctx, queryArgs.query, queryArgs.args...); err != nil {
			t.Fatalf("insert cleanup worker fixture: %v", err)
		}
	}
	for index, artifactID := range allArtifactIDs {
		version := cleanupTestVersion(t, filepath.Join(outputRoot, paths[index]))
		if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_artifact(id,work_id,relative_output_path,source_size_bytes,source_mtime,owner_operation_id,owner_operation_attempt,owner_job_id,state,staged_size_bytes,staged_mtime) VALUES(?,?,?,5,now(),?,1,?,'cleanup_eligible',?,?)`, artifactID, workID, filepath.ToSlash(paths[index]), creatorID, creatorJobID, version.SizeBytes, version.MTime); err != nil {
			t.Fatalf("register staged artifact: %v", err)
		}
	}

	candidates, err := repository.ListAutomaticSourceAnalysisArtifactCleanupCandidatesAfter(ctx, uuid.Nil, len(allArtifactIDs))
	if err != nil || len(candidates) != len(artifactIDs) {
		t.Fatalf("list cleanup candidates = %v, %v; want only canonical paths", candidates, err)
	}
	cleanup := service.NewSourceAnalysisArtifactCleanup(repository, riverClient)
	operation, err := cleanup.Admit(ctx, artifactIDs)
	if err != nil {
		t.Fatalf("admit cleanup with service args factory: %v", err)
	}
	if operation.RiverJobID == nil {
		t.Fatal("admitted cleanup operation has no River job ID")
	}
	operations := service.NewOperations(repository)
	oldJob := *operation.RiverJobID
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, oldJob); err != nil {
		t.Fatalf("lose queued cleanup delivery: %v", err)
	}
	if err := ReconcileInterruptedOperations(ctx, repository, operations, repository.RiverJobLiveness, runtimeSettings); err != nil {
		t.Fatalf("restore queued cleanup delivery at startup: %v", err)
	}
	recovered, err := repository.GetOperation(ctx, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.State != "queued" || recovered.Attempt != operation.Attempt+1 ||
		recovered.RiverJobID == nil || *recovered.RiverJobID == oldJob {
		t.Fatalf("operation's exact delivery was not restored: %+v", recovered)
	}
	operation = recovered
	worker := NewSourceAnalysisArtifactCleanupWorker(repository, operations)
	if err := worker.Work(ctx, &river.Job[service.SourceAnalysisArtifactCleanupJobArgs]{
		JobRow: &rivertype.JobRow{ID: oldJob}, Args: service.SourceAnalysisArtifactCleanupJobArgs{OperationID: operation.ID},
	}); !errors.Is(err, errCleanupDeliveryFence) {
		t.Fatalf("old cleanup job was not fenced: %v", err)
	}
	job := &rivertype.JobRow{ID: *operation.RiverJobID}
	deliveryCtx, settled := deliverydiagnostic.WithOutcome(ctx)
	var unversionedID uuid.UUID
	if versionFailure {
		// Cleanup sorts IDs, so make the earlier failure a missing version
		// and the later failure a changed file with a recorded version.
		first, second := 0, 1
		if artifactIDs[second].String() < artifactIDs[first].String() {
			first, second = second, first
		}
		unversionedID = artifactIDs[first]
		if _, err := db.ExecContext(ctx, `UPDATE source_analysis_artifact SET staged_size_bytes=NULL, staged_mtime=NULL WHERE id=?`, unversionedID); err != nil {
			t.Fatal(err)
		}
		replaced := filepath.Join(outputRoot, paths[second])
		if err := os.Rename(replaced, replaced+".original"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(replaced, []byte("changed staged artifact"), 0o600); err != nil {
			t.Fatal(err)
		}
		attemptedAt := time.Now().UTC().Truncate(time.Microsecond)
		job.Attempt, job.AttemptedAt = 1, &attemptedAt
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=?,attempted_at=? WHERE id=?`, job.Attempt, attemptedAt, job.ID); err != nil {
			t.Fatal(err)
		}
		stamp := deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt, AttemptedAt: attemptedAt}
		if staleStamp {
			stamp.AttemptedAt = stamp.AttemptedAt.Add(-time.Second)
		}
		deliveryCtx = deliverydiagnostic.WithExecutionStamp(deliveryCtx, stamp)
	}
	err = worker.Work(deliveryCtx, &river.Job[service.SourceAnalysisArtifactCleanupJobArgs]{
		JobRow: job, Args: service.SourceAnalysisArtifactCleanupJobArgs{OperationID: operation.ID},
	})
	if (err != nil) != staleStamp {
		t.Fatalf("run cleanup worker against PostgreSQL: err=%v, stale execution=%v", err, staleStamp)
	}

	stored, err := repository.GetOperation(ctx, operation.ID)
	if err != nil {
		t.Fatalf("read cleanup operation: %v", err)
	}
	wantState := "succeeded"
	if versionFailure {
		wantState = "failed"
	}
	if staleStamp {
		if stored.State != "running" || stored.FinishedAt != nil {
			t.Fatalf("stale terminal settlement did not roll back: %+v", stored)
		}
	} else if stored.State != wantState || stored.Stage != "finished" || stored.StartedAt == nil || stored.FinishedAt == nil {
		t.Fatalf("cleanup operation terminal fields = state %q stage %q started %v finished %v", stored.State, stored.Stage, stored.StartedAt, stored.FinishedAt)
	}
	outcome, reported := settled()
	if versionFailure && !staleStamp {
		want := deliverydiagnostic.Facts{
			Reason: deliverydiagnostic.ReasonFileVersionUnavailable, Stage: deliverydiagnostic.StageCleaningUp,
			Action: deliverydiagnostic.ActionCleanup, Role: deliverydiagnostic.RoleAnalysisArtifact, Impact: deliverydiagnostic.ImpactFailed,
		}
		if !reported || !deliverydiagnostic.FailureWasPersisted(deliveryCtx) || outcome != want {
			t.Fatalf("settled cleanup outcome = %+v, reported=%v, want committed %+v", outcome, reported, want)
		}
		var payload string
		err := db.NewRaw(`SELECT facts::text FROM operation_delivery_diagnostic WHERE operation_id=? AND operation_attempt=?
			AND river_job_id=? AND river_attempt=? AND river_attempted_at=? AND business_failed AND terminal_failure`,
			operation.ID, operation.Attempt, job.ID, job.Attempt, *job.AttemptedAt).Scan(ctx, &payload)
		if err != nil {
			t.Fatalf("read terminal cleanup diagnostic: %v", err)
		}
		var durable deliverydiagnostic.Facts
		if err := json.Unmarshal([]byte(payload), &durable); err != nil || durable != want {
			t.Fatalf("durable cleanup facts = %+v, err=%v, want %+v", durable, err, want)
		}
	} else {
		var count int
		err := db.NewRaw(`SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=?`, operation.ID).Scan(ctx, &count)
		if err != nil || count != 0 || reported {
			t.Fatalf("unexpected diagnostics: durable count=%d, reported=%v, err=%v", count, reported, err)
		}
	}
	if staleStamp {
		return // Only terminal operation settlement is fenced by this execution check.
	}
	var riverJobCount int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE id=? AND kind=? AND args->>'operation_id'=?`, *operation.RiverJobID, service.SourceAnalysisArtifactCleanupJobKind, operation.ID.String()).Scan(ctx, &riverJobCount); err != nil {
		t.Fatalf("read admitted River job: %v", err)
	}
	if riverJobCount != 1 {
		t.Fatalf("admitted cleanup River job count = %d, want persisted args for operation %s", riverJobCount, operation.ID)
	}
	cleanupDetail, err := repository.ReadOperationWithCleanupItems(ctx, operation.ID)
	if err != nil {
		t.Fatalf("read durable cleanup outcomes: %v", err)
	}
	items := cleanupDetail.CleanupItems
	if len(items) != len(artifactIDs) {
		t.Fatalf("cleanup outcome count = %d, want %d", len(items), len(artifactIDs))
	}
	for _, item := range items {
		if versionFailure && (item.ArtifactID == artifactIDs[0] || item.ArtifactID == artifactIDs[1]) {
			wantError := "The staged file does not match its recorded version. No file was removed."
			if item.ArtifactID == unversionedID {
				wantError = "No version was recorded for the staged file. No file was removed."
			}
			if item.State != "failed" || item.SafeError == nil || *item.SafeError != wantError {
				t.Errorf("cleanup outcome for unverifiable witness = state %q safe error %v", item.State, item.SafeError)
			}
		} else if item.State != "succeeded" || item.SafeError != nil {
			t.Errorf("cleanup outcome for %s = state %q safe error %v", item.ArtifactID, item.State, item.SafeError)
		}
		if want := wantRelativePaths[item.ArtifactID]; item.RelativePath != want {
			t.Errorf("cleanup outcome for %s has relative path %q, want %q", item.ArtifactID, item.RelativePath, want)
		}
	}
	for index, relativePath := range paths {
		_, err := os.Lstat(filepath.Join(outputRoot, relativePath))
		if index < len(artifactIDs) && (!versionFailure || index > 1) {
			if !os.IsNotExist(err) {
				t.Errorf("selected artifact %d remains or returned unexpected stat error: %v", index, err)
			}
		} else if err != nil {
			t.Errorf("retained artifact %d was removed or returned stat error: %v", index, err)
		}
	}
	var unselectedCount int
	if err := db.NewRaw(`SELECT count(*) FROM source_analysis_artifact WHERE id=? AND state='cleanup_eligible'`, allArtifactIDs[3]).Scan(ctx, &unselectedCount); err != nil {
		t.Fatalf("check unselected artifacts: %v", err)
	}
	if unselectedCount != 1 {
		t.Fatalf("unselected cleanup-eligible artifact count = %d, want 1", unselectedCount)
	}
}

func openCleanupWorkerRiver(t *testing.T, database *sql.DB) *river.Client[*sql.Tx] {
	t.Helper()
	driver := riverdatabasesql.New(database)
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		t.Fatalf("create River migrator: %v", err)
	}
	if _, err := migrator.Migrate(context.Background(), rivermigrate.DirectionUp, nil); err != nil {
		t.Fatalf("apply River migrations: %v", err)
	}
	client, err := river.NewClient(driver, &river.Config{})
	if err != nil {
		t.Fatalf("create insert-only River client: %v", err)
	}
	return client
}
