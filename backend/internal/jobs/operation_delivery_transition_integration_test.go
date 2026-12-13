//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCleanupOperationDeliveryTransitionUsesPostgreSQLFences(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	operations := service.NewOperations(repository)
	ctx := context.Background()
	baseJobID := int64(781203)
	sourceRootID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO source_root(id,configured_path,display_name,processing_mode) VALUES(?,?,?,'in_place')`, sourceRootID, "/cleanup-transition/"+uuid.NewString(), "cleanup transition"); err != nil {
		t.Fatalf("create source root for unsupported scan operation: %v", err)
	}

	for index, test := range []struct {
		name       string
		attempt    int
		jobOffset  int64
		kind       string
		targetRoot *uuid.UUID
		state      string
		wantChange bool
		wantError  bool
	}{
		{name: "valid exact attempt and job", attempt: 1, kind: persistence.SourceAnalysisArtifactCleanupOperationKind, state: "queued", wantChange: true},
		{name: "wrong attempt", attempt: 2, kind: persistence.SourceAnalysisArtifactCleanupOperationKind, state: "queued"},
		{name: "wrong job", attempt: 1, jobOffset: 1, kind: persistence.SourceAnalysisArtifactCleanupOperationKind, state: "queued"},
		{name: "unsupported kind", attempt: 1, kind: "scan_source", targetRoot: &sourceRootID, state: "queued"},
		{name: "terminal state", attempt: 1, kind: persistence.SourceAnalysisArtifactCleanupOperationKind, state: "succeeded", wantError: true},
		{name: "failed terminal state", attempt: 1, kind: persistence.SourceAnalysisArtifactCleanupOperationKind, state: "failed", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			operationJobID := baseJobID + int64(index)*10
			operation := &persistence.Operation{
				ID: uuid.New(), Kind: persistence.SourceAnalysisArtifactCleanupOperationKind,
				State: "queued", Stage: "queued", Attempt: 1, RiverJobID: &operationJobID,
				InputSnapshot: json.RawMessage(`{"artifact_ids":["` + uuid.NewString() + `"]}`),
			}
			if err := repository.CreateOperation(ctx, operation); err != nil {
				t.Fatalf("create cleanup operation: %v", err)
			}
			stage := "queued"
			var finishedAt *time.Time
			var startedAt *time.Time
			var safeError *string
			if test.state == "succeeded" || test.state == "failed" {
				stage = "cleaning_artifacts"
				started := time.Now().UTC()
				startedAt = &started
				finished := time.Now().UTC()
				finishedAt = &finished
			}
			if test.state == "failed" {
				message := "The cleanup operation failed."
				safeError = &message
			}
			if _, err := db.ExecContext(ctx, `UPDATE operation SET kind=?,state=?,stage=?,attempt=?,river_job_id=?,started_at=?,finished_at=?,target_source_root_id=?,safe_error=? WHERE id=?`, test.kind, test.state, stage, 1, operationJobID, startedAt, finishedAt, test.targetRoot, safeError, operation.ID); err != nil {
				t.Fatalf("prepare %s operation: %v", test.name, err)
			}
			before, err := repository.GetOperation(ctx, operation.ID)
			if err != nil {
				t.Fatalf("read operation before %s delivery: %v", test.name, err)
			}
			expected := *operation
			expected.Attempt = test.attempt
			expected.Kind = test.kind
			expected.State = test.state
			fenceJobID := *operation.RiverJobID + test.jobOffset
			expected.RiverJobID = &fenceJobID
			err = operations.RunningForDelivery(ctx, &expected, "cleaning_artifacts")
			if test.wantError {
				if err == nil {
					t.Fatal("terminal operation accepted a delivery transition")
				}
			}
			if !test.wantChange {
				if err == nil {
					t.Fatal("stale, terminal, or unsupported delivery was accepted")
				}
				after, readErr := repository.GetOperation(ctx, operation.ID)
				if readErr != nil {
					t.Fatalf("read operation after rejected %s delivery: %v", test.name, readErr)
				}
				if after.State != before.State || after.Stage != before.Stage || after.Attempt != before.Attempt ||
					!sameOperationJobID(after.RiverJobID, before.RiverJobID) ||
					!sameOperationTime(after.StartedAt, before.StartedAt) || !sameOperationTime(after.FinishedAt, before.FinishedAt) {
					t.Fatalf("rejected %s delivery changed persisted operation: before %+v, after %+v", test.name, before, after)
				}
				return
			}
			if err != nil {
				t.Fatalf("valid cleanup delivery transition: %v", err)
			}
			if test.wantChange {
				stored, err := repository.GetOperation(ctx, operation.ID)
				if err != nil {
					t.Fatalf("read transitioned cleanup operation: %v", err)
				}
				if stored.State != "running" || stored.Stage != "cleaning_artifacts" || stored.StartedAt == nil {
					t.Fatalf("transitioned cleanup operation = state %q stage %q started_at %v", stored.State, stored.Stage, stored.StartedAt)
				}
			}
		})
	}
}

func TestMoveTerminalDiagnosticCommitsOnlyForExactDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	store := persistence.NewOperationDiagnosticStore(db.DB)
	worker := &MoveWorker{operations: service.NewOperations(repository)}
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "move_tools_root", State: "running", Stage: "rolled_back",
		Attempt: 1, InputSnapshot: json.RawMessage(`{}`),
	}
	stamp := deliverydiagnostic.ExecutionStamp{Attempt: 2, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at)
		VALUES ('operation_v1',jsonb_build_object('operation_id',?::text),'running','tools',?,?) RETURNING id`,
		operation.ID, stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &stamp.JobID); err != nil {
		t.Fatal(err)
	}
	operation.RiverJobID = &stamp.JobID
	if _, err := db.NewInsert().Model(operation).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	owner, found, err := store.FindOwner(ctx, stamp, operation.ID)
	if !found || err != nil {
		t.Fatalf("diagnostic owner: found=%v err=%v", found, err)
	}
	cause := fmt.Errorf("private tool directory: %w", context.DeadlineExceeded)
	stale := stamp
	stale.AttemptedAt = stale.AttemptedAt.Add(-time.Microsecond)
	staleCtx, staleOutcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, stale))
	if err := worker.fail(staleCtx, operation, cause); err == nil {
		t.Fatal("stale execution acknowledged a terminal failure")
	}
	if _, settled := staleOutcome(); settled {
		t.Fatal("stale execution reported a committed failure")
	}
	stored, err := repository.GetOperation(ctx, operation.ID)
	if err != nil || stored.State != "running" || stored.Stage != "rolled_back" {
		t.Fatalf("stale execution changed move: %+v, %v", stored, err)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=?`, operation.ID).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("stale execution diagnostic: count=%d err=%v", count, err)
	}

	stamped, outcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, stamp))
	if err := worker.fail(stamped, operation, cause); err != nil {
		t.Fatal(err)
	}
	if facts, settled := outcome(); !settled || !deliverydiagnostic.FailureWasPersisted(stamped) || facts.Reason != "deadline_exceeded" {
		t.Fatalf("move terminal report: facts=%+v settled=%v", facts, settled)
	}
	stored, err = repository.GetOperation(ctx, operation.ID)
	if err != nil || stored.State != "failed" || stored.Stage != "move" || stored.FinishedAt == nil || stored.SafeError == nil {
		t.Fatalf("settled move: %+v, %v", stored, err)
	}
	if changed, err := store.Record(ctx, owner, stamp, deliverydiagnostic.Facts{Reason: "filesystem_error"}, false); err != nil || changed {
		t.Fatalf("late cleanup overwrote terminal facts: changed=%v err=%v", changed, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, stamp.JobID); err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := db.NewRaw(`SELECT facts::text FROM operation_delivery_diagnostic
		WHERE operation_id=? AND operation_attempt=? AND river_job_id=? AND river_attempt=? AND river_attempted_at=? AND business_failed AND terminal_failure`,
		operation.ID, operation.Attempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &payload); err != nil {
		t.Fatal(err)
	}
	var facts deliverydiagnostic.Facts
	if err := json.Unmarshal([]byte(payload), &facts); err != nil {
		t.Fatal(err)
	}
	if facts.Reason != "deadline_exceeded" || facts.Action != deliverydiagnostic.ActionMoveTools ||
		facts.Stage != deliverydiagnostic.StageMovingTools || facts.Role != deliverydiagnostic.RoleTool ||
		facts.Impact != deliverydiagnostic.ImpactFailed || strings.Contains(payload, "private tool directory") {
		t.Fatalf("persisted terminal move facts = %s", payload)
	}
}

func sameOperationJobID(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func sameOperationTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}
