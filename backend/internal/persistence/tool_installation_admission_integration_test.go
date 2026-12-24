//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestToolInstallationDoesNotReserveOverUnfinishedRiverWork(t *testing.T) {
	t.Parallel()
	ctx, db, repo, rawClient, root := newToolInstallationAdmissionFixture(t)
	work := persistence.NewWorkEnqueuer(db.DB, rawClient)
	args := persistence.LibraryEditionArtworkArgs{ReleaseMBID: uuid.NewString()}
	for _, state := range []string{"available", "pending", "running", "scheduled", "retryable"} {
		t.Run(state, func(t *testing.T) {
			job, err := work.Insert(ctx, args, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state=? WHERE id=?`, state, job.Job.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := enqueueToolInstallation(ctx, repo, work, root, "8.0"); !errors.Is(err, persistence.ErrWorkBlocksToolInstallation) {
				t.Fatalf("install with %s work: %v", state, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed', finalized_at=now() WHERE id=?`, job.Job.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
	assertC07OnlyRows(t, ctx, db, 0, 0)
	if _, err := rawClient.Insert(ctx, toolAdmissionTickArgs{}, &river.InsertOpts{Metadata: []byte(`{"periodic":true}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := enqueueToolInstallation(ctx, repo, work, root, "8.0"); err != nil {
		t.Fatalf("idle periodic tick blocked installation: %v", err)
	}
}

func TestLostInstallationDeliveryWaitsForWorkAndDoesNotRetarget(t *testing.T) {
	t.Parallel()
	ctx, db, repo, rawClient, root := newToolInstallationAdmissionFixture(t)
	work := persistence.NewWorkEnqueuer(db.DB, rawClient)
	repo.SetRiverInserter(work)
	original, err := enqueueToolInstallation(ctx, repo, work, root, "8.0")
	if err != nil {
		t.Fatal(err)
	}
	oldJob := *original.RiverJobID
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, oldJob); err != nil {
		t.Fatal(err)
	}
	ordinaryArgs := persistence.LibraryEditionArtworkArgs{ReleaseMBID: uuid.NewString()}
	ordinary, err := work.Insert(ctx, ordinaryArgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := repo.RestoreLostToolsDeliveries(ctx, oldJob); err != nil || len(ids) != 0 {
		t.Fatalf("recovery while ordinary work is active = %v, %v", ids, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, ordinary.Job.ID); err != nil {
		t.Fatal(err)
	}
	if ids, err := repo.RestoreLostToolsDeliveries(ctx, oldJob); err != nil || len(ids) != 1 || ids[0] != original.ID {
		t.Fatalf("recovery after ordinary work completed = %v, %v", ids, err)
	}
	rebound, err := repo.GetOperation(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rebound.State != "queued" || rebound.Attempt != original.Attempt+1 || rebound.RiverJobID == nil ||
		*rebound.RiverJobID == oldJob || rebound.TargetInstallationID == nil ||
		*rebound.TargetInstallationID != *original.TargetInstallationID {
		t.Fatalf("replacement changed installation target: %+v", rebound)
	}
	if _, err := work.Insert(ctx, ordinaryArgs, nil); !errors.Is(err, persistence.ErrToolInstallationActive) {
		t.Fatalf("replacement did not reserve the installation admission gate: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, *rebound.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if ids, err := repo.RestoreLostToolsDeliveries(ctx, *rebound.RiverJobID); err != nil || len(ids) != 1 || ids[0] != original.ID {
		t.Fatalf("settle exhausted installation = %v, %v", ids, err)
	}
	installation, err := repo.GetInstallation(ctx, *original.TargetInstallationID)
	if err != nil {
		t.Fatal(err)
	}
	if installation.State != "failed" {
		t.Fatalf("terminal job left installation in state %q", installation.State)
	}
}

func TestToolInstallationAndRiverWorkReserveAtomically(t *testing.T) {
	t.Parallel()
	t.Run("work wins", func(t *testing.T) {
		ctx, db, repo, rawClient, root := newToolInstallationAdmissionFixture(t)
		work := persistence.NewWorkEnqueuer(db.DB, rawClient)
		tx, err := db.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		args := persistence.LibraryEditionArtworkArgs{ReleaseMBID: uuid.NewString()}
		if _, err := work.InsertManyTx(ctx, tx, []river.InsertManyParams{{Args: args}}); err != nil {
			t.Fatal(err)
		}
		if _, err := enqueueToolInstallation(ctx, repo, work, root, "8.0"); !errors.Is(err, persistence.ErrWorkBlocksToolInstallation) {
			t.Fatalf("install raced uncommitted work: %v", err)
		}
		assertC07OnlyRows(t, ctx, db, 0, 0)
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if _, err := enqueueToolInstallation(ctx, repo, work, root, "8.0"); err != nil {
			t.Fatalf("rolled-back work blocked installation: %v", err)
		}
	})
	t.Run("installation wins", func(t *testing.T) {
		ctx, db, repo, rawClient, root := newToolInstallationAdmissionFixture(t)
		pausingClient := &toolAdmissionPausingClient{
			Client: rawClient, inserted: make(chan struct{}), commit: make(chan struct{}),
		}
		work := persistence.NewWorkEnqueuer(db.DB, pausingClient)
		result := make(chan error, 1)
		go func() {
			_, err := enqueueToolInstallation(ctx, repo, work, root, "8.0")
			result <- err
		}()
		select {
		case <-pausingClient.inserted:
		case err := <-result:
			t.Fatalf("install failed before inserting its job: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		args := persistence.LibraryEditionArtworkArgs{ReleaseMBID: uuid.NewString()}
		if _, err := work.Insert(ctx, args, nil); !errors.Is(err, persistence.ErrToolInstallationActive) {
			t.Fatalf("work raced uncommitted install: %v", err)
		}
		if _, err := work.Insert(ctx, persistence.PublicationSourceCleanupRequestArgs{OriginID: uuid.New()}, nil); err != nil {
			t.Fatalf("cleanup dispatch blocked by uncommitted install: %v", err)
		}
		close(pausingClient.commit)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if _, err := work.Insert(ctx, args, nil); !errors.Is(err, persistence.ErrToolInstallationActive) {
			t.Fatalf("work ignored durable reservation: %v", err)
		}
		if _, err := work.Insert(ctx, persistence.PublicationSourceCleanupRequestArgs{OriginID: uuid.New()}, nil); err != nil {
			t.Fatalf("cleanup dispatch blocked by committed install: %v", err)
		}
		if err := repo.RunInlineWork(ctx, func(context.Context) error {
			return errors.New("inline work ran during installation")
		}); !errors.Is(err, persistence.ErrToolInstallationActive) {
			t.Fatalf("inline work ignored durable reservation: %v", err)
		}
		assertC07OnlyRows(t, ctx, db, 1, 1)
	})
}

func TestToolInstallationReservationEndsWithItsDelivery(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"completed", "cancelled", "recovered"} {
		t.Run(state, func(t *testing.T) {
			ctx, db, repo, rawClient, root := newToolInstallationAdmissionFixture(t)
			work := persistence.NewWorkEnqueuer(db.DB, rawClient)
			install, err := enqueueToolInstallation(ctx, repo, work, root, "8.0")
			if err != nil {
				t.Fatal(err)
			}
			args := persistence.LibraryEditionArtworkArgs{ReleaseMBID: uuid.NewString()}
			if state != "cancelled" {
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running' WHERE id=?`, *install.RiverJobID); err != nil {
					t.Fatal(err)
				}
				ok, err := claimTestToolsExecution(ctx, repo, install, *install.RiverJobID)
				if err != nil || !ok {
					t.Fatalf("claim installation: %v, %v", ok, err)
				}
				if _, err := repo.FailInstallationDelivery(ctx, install.ID, install.Attempt, *install.RiverJobID, *install.TargetInstallationID, "verify", "fixture"); err != nil {
					t.Fatal(err)
				}
				if _, err := work.Insert(ctx, args, nil); !errors.Is(err, persistence.ErrToolInstallationActive) {
					t.Fatalf("work ignored the running installation's filesystem claim: %v", err)
				}
				if err := repo.ReleaseToolsExecutionDelivery(ctx, install.ID, install.Attempt, *install.RiverJobID, "install"); err != nil {
					t.Fatal(err)
				}
			}
			switch state {
			case "completed":
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed', finalized_at=now() WHERE id=?`, *install.RiverJobID); err != nil {
					t.Fatal(err)
				}
			case "cancelled":
				if _, err := rawClient.JobCancel(ctx, *install.RiverJobID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := work.Insert(ctx, args, nil); err != nil {
				t.Fatalf("work not admitted after %s installation: %v", state, err)
			}
			if state != "cancelled" {
				_, err := repo.RetryOperationAndEnqueue(ctx, install.ID, work, service.OperationJobArgs{OperationID: install.ID}, nil)
				if !errors.Is(err, persistence.ErrWorkBlocksToolInstallation) {
					t.Fatalf("installation retry bypassed unfinished work: %v", err)
				}
			}
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed', finalized_at=now() WHERE kind=?`, args.Kind()); err != nil {
				t.Fatal(err)
			}
			if state == "recovered" {
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='retryable' WHERE id=?`, *install.RiverJobID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := enqueueToolInstallation(ctx, repo, work, root, "8.1"); err != nil {
				t.Fatalf("new installation blocked by the settled delivery: %v", err)
			}
		})
	}
}

func TestInstallationSettlementWakesPendingAnalysisWhileClaimBorrowed(t *testing.T) {
	for _, outcome := range []string{"failed", "succeeded"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, db, repo, rawClient, toolsRoot := newToolInstallationAdmissionFixture(t)
			work := persistence.NewWorkEnqueuer(db.DB, rawClient)
			repo.SetRiverInserter(work)
			install, err := enqueueToolInstallation(ctx, repo, work, toolsRoot, "8.0")
			if err != nil {
				t.Fatal(err)
			}
			delivery := deliverydiagnostic.ExecutionStamp{
				JobID: *install.RiverJobID, Attempt: 1, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
			}
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running', attempt=?, attempted_at=? WHERE id=?`, delivery.Attempt, delivery.AttemptedAt, delivery.JobID); err != nil {
				t.Fatal(err)
			}
			claimed, err := claimTestToolsExecution(ctx, repo, install, *install.RiverJobID)
			if err != nil || !claimed {
				t.Fatalf("claim installation: %v, %v", claimed, err)
			}

			path := t.TempDir()
			root := &persistence.SourceRoot{ID: uuid.New(), ConfiguredPath: path, DisplayName: "wake test", ProcessingMode: "in_place", Status: persistence.SourceRootStatusAvailable}
			if err := persistence.NewSourceInventoryRepository(db).CreateSourceRoot(ctx, root); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewUpdate().Model((*persistence.SourceRoot)(nil)).Set("inventory_path=?", path).Set("scan_generation=1").Where("id=?", root.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			finished := time.Now().UTC()
			scan := &persistence.Operation{ID: uuid.New(), Kind: "scan_source", State: "succeeded", Stage: "completed", InputSnapshot: []byte(`{}`), TargetSourceRootID: &root.ID, Attempt: 1, FinishedAt: &finished}
			if _, err := db.NewInsert().Model(scan).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().UTC().Truncate(time.Microsecond)
			location := &persistence.SourceLocation{SourceFile: domain.SourceFile{ID: uuid.New(), SourceRootID: root.ID, RelativePath: "audio.flac", SizeBytes: 10, Mtime: stamp, LastSeenScanGeneration: 1, ProbeStatus: persistence.SourceProbeStatusAudio}}
			if _, err := db.NewInsert().Model(location).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			pending := &persistence.SourceAnalysisWork{ID: uuid.New(), LocationID: location.ID, CurrentLocationID: &location.ID, SourceRootID: root.ID, ConfiguredPath: path, InventoryPath: path, RelativePath: location.RelativePath, SizeBytes: 10, Mtime: stamp, OriginScanOperationID: scan.ID}
			if _, err := db.NewInsert().Model(pending).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewInsert().Model(&persistence.SourceAnalysisStep{WorkID: pending.ID, Step: string(persistence.SourceStepProbe), State: "pending"}).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name, setting_value) VALUES ('setup_completed_at', 'fixture') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
				t.Fatal(err)
			}
			settle := func() (bool, bool, error) {
				if outcome == "failed" {
					stamped := deliverydiagnostic.WithExecutionStamp(ctx, delivery)
					return repo.FailInstallationDeliveryWithDiagnostic(stamped, install.ID, install.Attempt, delivery.JobID, *install.TargetInstallationID, "verify", "fixture",
						deliverydiagnostic.Facts{Reason: "deadline_exceeded", Action: deliverydiagnostic.ActionInstallTool, Stage: deliverydiagnostic.StageInstallingTool})
				}
				changed, err := repo.FinalizeInstallation(ctx, install.ID, install.Attempt, *install.RiverJobID, *install.TargetInstallationID, "ffmpeg", "linux", "amd64", "active_ffmpeg_installation_id", tools.VerificationResult{Version: "synthetic", Evidence: map[string]string{"ffmpeg": "synthetic"}}, time.Now().UTC())
				return changed, false, err
			}
			repo.SetRiverInserter(persistence.NewWorkEnqueuer(db.DB, &failingWakeAdmissionClient{Client: rawClient}))
			if changed, committed, err := settle(); changed || committed || !errors.Is(err, errAdmissionWakeInsert) {
				t.Fatalf("settle with failed wake: changed=%v committed=%v err=%v", changed, committed, err)
			}
			var state string
			if err := db.NewRaw("SELECT state FROM operation WHERE id=?", install.ID).Scan(ctx, &state); err != nil || state != "running" {
				t.Fatalf("operation after rollback = %q, %v", state, err)
			}
			if target, err := repo.GetInstallation(ctx, *install.TargetInstallationID); err != nil || target.State != "preparing" {
				t.Fatalf("installation after rollback = %+v, %v", target, err)
			}
			var count int
			if err := db.NewRaw(`SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=?`, install.ID).Scan(ctx, &count); err != nil || count != 0 {
				t.Fatalf("diagnostic after rollback: count=%d err=%v", count, err)
			}
			repo.SetRiverInserter(work)
			changed, committed, err := settle()
			if err != nil || !changed || committed != (outcome == "failed") {
				t.Fatalf("settle installation: changed=%v committed=%v err=%v", changed, committed, err)
			}
			if err := db.NewRaw("SELECT state FROM operation WHERE id=?", install.ID).Scan(ctx, &state); err != nil || state != outcome {
				t.Fatalf("operation state = %q, %v", state, err)
			}
			if outcome == "failed" {
				var reason string
				if err := db.NewRaw(`SELECT facts->>'delivery_reason' FROM operation_delivery_diagnostic
					WHERE operation_id=? AND operation_attempt=? AND river_job_id=? AND river_attempt=? AND river_attempted_at=? AND business_failed AND terminal_failure`,
					install.ID, install.Attempt, delivery.JobID, delivery.Attempt, delivery.AttemptedAt).Scan(ctx, &reason); err != nil || reason != "deadline_exceeded" {
					t.Fatalf("terminal installation diagnostic = %q, %v", reason, err)
				}
			}
			if err := db.NewRaw("SELECT count(*) FROM river_job WHERE kind=? AND args->>'root_id'=?", persistence.SourceAnalysisRootWakeJobKind, root.ID.String()).Scan(ctx, &count); err != nil || count != 1 {
				t.Fatalf("wake count = %d, %v", count, err)
			}
			preflight := false
			err = repo.RunInlineWork(ctx, func(context.Context) error {
				preflight = true
				return nil
			})
			if !errors.Is(err, persistence.ErrToolInstallationActive) || preflight {
				t.Fatalf("wake preflight ran under borrowed claim: %v, %v", preflight, err)
			}
			if _, err := work.Insert(ctx, service.SourceAnalysisJobArgs{OperationID: uuid.New()}, nil); !errors.Is(err, persistence.ErrToolInstallationActive) {
				t.Fatalf("analysis ignored borrowed claim: %v", err)
			}
			if err := repo.ReleaseToolsExecutionDelivery(ctx, install.ID, install.Attempt, *install.RiverJobID, "install"); err != nil {
				t.Fatal(err)
			}
			if _, err := work.Insert(ctx, service.SourceAnalysisJobArgs{OperationID: uuid.New()}, nil); err != nil {
				t.Fatalf("analysis blocked after claim release: %v", err)
			}
		})
	}
}

var errAdmissionWakeInsert = errors.New("wake insertion failed")

type failingWakeAdmissionClient struct{ *river.Client[*sql.Tx] }

func (c *failingWakeAdmissionClient) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if _, ok := args.(persistence.SourceAnalysisRootWakeArgs); ok {
		return nil, errAdmissionWakeInsert
	}
	return c.Client.InsertTx(ctx, tx, args, opts)
}

type toolAdmissionTickArgs struct{}

func (toolAdmissionTickArgs) Kind() string { return "test_tool_admission_tick" }

type toolAdmissionPausingClient struct {
	*river.Client[*sql.Tx]
	inserted chan struct{}
	commit   chan struct{}
}

func (c *toolAdmissionPausingClient) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	result, err := c.Client.InsertTx(ctx, tx, args, opts)
	if err != nil || args.Kind() != (service.OperationJobArgs{}).Kind() {
		return result, err
	}
	close(c.inserted)
	select {
	case <-c.commit:
		return result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func newToolInstallationAdmissionFixture(t *testing.T) (context.Context, *bun.DB, *persistence.SetupManagerRepository, *river.Client[*sql.Tx], string) {
	t.Helper()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, db, persistence.NewSetupManagerRepository(db), client, c07ToolsRoot(t, ctx, db)
}

func enqueueToolInstallation(ctx context.Context, repo *persistence.SetupManagerRepository, client persistence.RiverInserter, root, release string) (*persistence.Operation, error) {
	installation := &persistence.ToolInstallation{
		ID: uuid.New(), PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
		SourceName: "test", ReleaseIdentity: release, RelativePath: filepath.ToSlash(filepath.Join("ffmpeg", release)),
		State: "preparing", ArtifactIdentities: []byte(`[]`),
	}
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "install", State: "queued", Stage: "queued", TargetInstallationID: &installation.ID,
		InputSnapshot: []byte(`{"schema_version":2,"target_identity":` + strconv.Quote("ffmpeg:test:"+release+":linux:amd64") +
			`,"tools_root":` + strconv.Quote(root) + `}`),
	}
	return operation, repo.CreateInstallationOperationAndEnqueue(ctx, root, installation, operation, client, service.OperationJobArgs{OperationID: operation.ID}, nil)
}
