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
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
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
		close(pausingClient.commit)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if _, err := work.Insert(ctx, args, nil); !errors.Is(err, persistence.ErrToolInstallationActive) {
			t.Fatalf("work ignored durable reservation: %v", err)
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
				ok, err := repo.ClaimToolsExecutionDelivery(ctx, install.ID, install.Attempt, *install.RiverJobID, "install")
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
