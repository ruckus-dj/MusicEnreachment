//go:build integration

package persistence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLostRunningMoveWaitsForBorrowerAndRetainsIntent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	// Close each returned DB connection. The owner must still protect the
	// native callback when there is no PostgreSQL session left to hold a lock.
	db.SetMaxIdleConns(0)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	repository := NewSetupManagerRepository(db)
	repository.SetRiverInserter(NewWorkEnqueuer(db.DB, client))
	id := uuid.New()
	job, err := client.Insert(ctx, ToolsOperationArgs{OperationID: id}, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldJob := job.Job.ID
	destination, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	intent, err := json.Marshal(map[string]any{"schema_version": 1, "old_root": filepath.Join(t.TempDir(), "unavailable"), "new_root": destination})
	if err != nil {
		t.Fatal(err)
	}
	operation := &Operation{ID: id, Kind: "move_tools_root", State: "queued", Stage: "queued", Attempt: 1, RiverJobID: &oldJob, InputSnapshot: intent}
	if _, err := db.NewInsert().Model(operation).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	finished := time.Now()
	previous := &Operation{
		ID: uuid.New(), Kind: operation.Kind, State: "succeeded", Stage: "succeeded",
		Attempt: 1, InputSnapshot: intent, FinishedAt: &finished,
	}
	if _, err := db.NewInsert().Model(previous).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := repository.GetOperation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	peer := NewSetupManagerRepository(db)
	peer.SetRiverInserter(NewWorkEnqueuer(db.DB, client))
	if err := repository.WithToolsExecutionLease(ctx, id, func(leaseCtx context.Context) error {
		if ok, err := repository.ClaimToolsExecutionDelivery(leaseCtx, id, 1, oldJob, operation.Kind); err != nil || !ok {
			t.Fatalf("claim tools move = %v, %v", ok, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE operation SET stage='switched' WHERE id=?`, id); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, oldJob); err != nil {
			return err
		}
		if stats := db.Stats(); stats.OpenConnections != 0 {
			t.Fatalf("native lease should be independent of PostgreSQL connections: %+v", stats)
		}
		if err := tools.CleanupOperationStaging(destination, previous.ID); err != nil {
			return err
		}
		if err := peer.WithToolsExecutionLease(ctx, previous.ID, func(context.Context) error {
			t.Error("startup cleanup entered the same staging root during a move")
			return nil
		}); !errors.Is(err, ErrToolsExecutionClaimHeld) {
			t.Fatalf("shared root lease during another operation = %v", err)
		}
		if ids, err := peer.RestoreLostToolsDeliveries(ctx, oldJob); err != nil || len(ids) != 0 {
			t.Fatalf("recovery while borrowed = %v, %v", ids, err)
		}
		if err := peer.WithToolsExecutionLease(ctx, id, func(context.Context) error {
			t.Error("startup recovery entered a live peer's callback")
			return nil
		}); !errors.Is(err, ErrToolsExecutionClaimHeld) {
			t.Fatalf("startup lease while borrowed = %v", err)
		}
		// Model process exit: the OS lease closes, but no durable release runs.
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ids, err := peer.RestoreLostToolsDeliveries(ctx, oldJob); err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("recovery after borrower stopped = %v, %v", ids, err)
	}
	rebound, err := repository.GetOperation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if rebound.State != "running" || rebound.Stage != "switched" || rebound.Attempt != 2 || rebound.RiverJobID == nil ||
		*rebound.RiverJobID == oldJob || !bytes.Equal(rebound.InputSnapshot, before.InputSnapshot) {
		t.Fatalf("replacement changed tools intent or recovery stage: %+v", rebound)
	}
	if err := repository.WithToolsExecutionLease(ctx, id, func(leaseCtx context.Context) error {
		if ok, err := repository.ClaimToolsExecutionDelivery(leaseCtx, id, 1, oldJob, operation.Kind); err != nil || ok {
			t.Fatalf("stale claim = %v, %v", ok, err)
		}
		if ok, err := repository.ClaimToolsExecutionDelivery(leaseCtx, id, rebound.Attempt, *rebound.RiverJobID, operation.Kind); err != nil || !ok {
			t.Fatalf("replacement claim = %v, %v", ok, err)
		}
		return nil // Crash before releasing the replacement claim this time too.
	}); err != nil {
		t.Fatal(err)
	}
	// Startup can see a surviving nonterminal row. It must leave the
	// delivery to River and not prevent later terminal-event recovery.
	if err := peer.WithToolsExecutionLease(ctx, id, func(leaseCtx context.Context) error {
		handled, changed, err := peer.RecoverClaimedToolsAtStartup(leaseCtx, rebound)
		if !handled || changed || err != nil {
			t.Fatalf("startup with surviving River job = %v, %v, %v", handled, changed, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, *rebound.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if ids, err := repository.RestoreLostToolsDeliveries(ctx, *rebound.RiverJobID); err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("settle exhausted replacement = %v, %v", ids, err)
	}
	settled, err := repository.GetOperation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if settled.State != "failed" || settled.Stage != "switched" || settled.SafeError == nil || settled.Attempt != rebound.Attempt ||
		*settled.RiverJobID != *rebound.RiverJobID || !bytes.Equal(settled.InputSnapshot, before.InputSnapshot) {
		t.Fatalf("terminal settlement changed recovery authority: %+v", settled)
	}
	var retained bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM tools_execution_claim
		WHERE operation_id=? AND attempt=? AND river_job_id=? AND NOT borrowed)`, id, settled.Attempt, settled.RiverJobID).
		Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("terminal settlement lost its exact recovery claim: %v, %v", retained, err)
	}

	// A callback can die after the application failure committed as well.
	oldJob = *settled.RiverJobID
	if err := repository.WithToolsExecutionLease(ctx, id, func(leaseCtx context.Context) error {
		if ok, err := repository.ClaimToolsExecutionDelivery(leaseCtx, id, settled.Attempt, oldJob, operation.Kind); err != nil || !ok {
			t.Fatalf("claim terminal cleanup = %v, %v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, oldJob); err != nil {
		t.Fatal(err)
	}
	if ids, err := peer.RestoreLostToolsDeliveries(ctx, oldJob); err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("relinquish failed delivery = %v, %v", ids, err)
	}
	afterFailure, err := repository.GetOperation(ctx, id)
	if err != nil || afterFailure.State != "failed" || afterFailure.Attempt != settled.Attempt || *afterFailure.RiverJobID != oldJob {
		t.Fatalf("failed delivery was replayed: %+v, %v", afterFailure, err)
	}
}

func TestToolsExecutionLeaseDoesNotCreateUnadmittedPaths(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := NewSetupManagerRepository(db)
	for _, tc := range []struct {
		name string
		kind string
		root string
	}{
		{name: "non-tools operation", kind: "scan_source", root: t.TempDir()},
		{name: "missing confirmed root", kind: "move_tools_root", root: filepath.Join(t.TempDir(), "missing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := json.Marshal(map[string]string{"tools_root": tc.root, "new_root": tc.root})
			if err != nil {
				t.Fatal(err)
			}
			operation := &Operation{ID: uuid.New(), Kind: tc.kind, State: "queued", Stage: "queued", Attempt: 1, InputSnapshot: snapshot}
			if _, err := db.NewInsert().Model(operation).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if err := repository.WithToolsExecutionLease(ctx, operation.ID, func(context.Context) error {
				t.Error("unadmitted callback ran")
				return nil
			}); !errors.Is(err, ErrToolsExecutionLeaseUnavailable) {
				t.Fatalf("acquire unadmitted lease: %v", err)
			}
			if _, err := os.Stat(filepath.Join(tc.root, ".staging")); !os.IsNotExist(err) {
				t.Fatalf("unexpected staging path: %v", err)
			}
		})
	}
}
