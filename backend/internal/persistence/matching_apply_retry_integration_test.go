//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
)

func TestMatchingApplySameDeliveryRetryRecoveryPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	fixture := newIncomingMatchFixture(t, ctx, db)
	setup := persistence.NewSetupManagerRepository(db)
	client := openScanEnqueueRiver(t, db)
	parentID := uuid.New()
	finishedAt := time.Now()
	if err := setup.CreateOperation(ctx, &persistence.Operation{ID: parentID, Kind: "matching_evaluation_v1", State: "succeeded", Stage: "complete", InputSnapshot: json.RawMessage(`{}`), FinishedAt: &finishedAt}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_run(id, operation_id, plan_admission_key, plan_digest, immutable_plan, grouping_revision,
		grouping_epoch, provider_source_id, provider_configuration_identity, policy_version, state, execution_epoch)
		SELECT ?, ?, ?, ?, '{}'::jsonb, revision, ?, ?, 'test', 'matching-rapidfuzz-v1', 'succeeded', 1
		FROM incoming_grouping_state WHERE singleton=true`,
		parentID, parentID, "retry-"+parentID.String(), make([]byte, 32), fixture.groupingEpoch, fixture.source).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	snapshot, err := json.Marshal(map[string]any{"schema_version": 1, "parent_run_id": parentID, "group_id": fixture.group.ID, "evaluation_revision": "revision", "execution_epoch": 1})
	if err != nil {
		t.Fatal(err)
	}
	op := &persistence.Operation{ID: id, Kind: persistence.MatchingApplyOperationKind, State: "queued", Stage: "queued", InputSnapshot: snapshot}
	if err := setup.CreateOperationAndEnqueue(ctx, op, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_apply_request(group_id,parent_run_id,evaluation_revision,apply_operation_id) VALUES (?,?,?,?)`, fixture.group.ID, parentID, "revision", id).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	jobID := *op.RiverJobID
	setState := func(operationState, stage, jobState string) {
		t.Helper()
		if _, err := db.NewRaw(`UPDATE operation SET state=?, stage=?, provider_delivery_claimed_at=now(),
			finished_at=CASE WHEN ?='failed' THEN now() ELSE NULL END,
			safe_error=CASE WHEN ?='failed' THEN 'failed' ELSE NULL END WHERE id=?`, operationState, stage, operationState, operationState, id).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.NewRaw(`UPDATE river_job SET state=?::river_job_state, finalized_at=CASE WHEN ?='discarded' THEN now() ELSE NULL END WHERE id=?`, jobState, jobState, jobID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	assertState := func(wantJobState string, wantAttempt int, wantClaim bool) {
		t.Helper()
		var got struct {
			JobID   int64  `bun:"river_job_id"`
			Attempt int    `bun:"attempt"`
			Claimed bool   `bun:"claimed"`
			State   string `bun:"job_state"`
			Count   int    `bun:"job_count"`
			Epoch   int64  `bun:"provider_execution_epoch"`
		}
		if err := db.NewRaw(`SELECT operation.river_job_id, operation.attempt, operation.provider_delivery_claimed_at IS NOT NULL AS claimed,
			operation.provider_execution_epoch, job.state AS job_state, (SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?) AS job_count
			FROM operation JOIN river_job job ON job.id=operation.river_job_id WHERE operation.id=?`,
			persistence.MatchingApplyOperationKind, id.String(), id).Scan(ctx, &got); err != nil {
			t.Fatal(err)
		}
		if got.JobID != jobID || got.Attempt != wantAttempt || got.Claimed != wantClaim || got.State != wantJobState || got.Count != 1 {
			t.Fatalf("unexpected delivery: %+v", got)
		}
	}
	setState("running", "working", "running")
	if _, err := setup.RequeueMatchingApplyOperation(ctx, id, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil, true); err != nil {
		t.Fatal(err)
	}
	assertState("running", op.Attempt, true)
	setState("failed", "failed", "discarded")
	if _, err := setup.RequeueMatchingApplyOperation(ctx, id, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil, false); err != nil {
		t.Fatal(err)
	}
	assertState("available", op.Attempt+1, false)
	setState("running", "deferred:tool_installation", "discarded")
	if err := setup.RecoverMatchingApplyForTerminalJob(ctx, client, jobID+100000); err != nil {
		t.Fatal(err)
	}
	assertState("discarded", op.Attempt+1, true)
	if err := setup.RecoverMatchingApplyForTerminalJob(ctx, client, jobID); err != nil {
		t.Fatal(err)
	}
	assertState("available", op.Attempt+1, false)
	setState("running", "working", "discarded")
	if err := setup.RecoverMatchingApplyForTerminalJob(ctx, client, jobID+100000); err != nil {
		t.Fatal(err)
	}
	assertState("discarded", op.Attempt+1, true)
	if err := setup.RecoverMatchingApplyForTerminalJob(ctx, client, jobID); err != nil {
		t.Fatal(err)
	}
	failed, err := setup.GetOperation(ctx, id)
	if err != nil || failed.State != "failed" || failed.SafeError == nil || failed.ProviderDeliveryClaimedAt != nil {
		t.Fatalf("terminal active apply not failed: %+v, %v", failed, err)
	}
	if _, err := setup.RequeueMatchingApplyOperation(ctx, id, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil, false); err != nil {
		t.Fatalf("retry settled same delivery: %v", err)
	}
	assertState("available", op.Attempt+2, false)
	setState("running", "working", "discarded")
	if err := setup.RecoverUndeliveredMatchingApplies(ctx, client); err != nil {
		t.Fatal(err)
	}
	failed, err = setup.GetOperation(ctx, id)
	if err != nil || failed.State != "failed" {
		t.Fatalf("catch-up did not settle terminal apply: %+v, %v", failed, err)
	}
	setState("failed", "failed", "discarded")
	if _, err := db.NewRaw(`UPDATE river_job SET args='{"operation_id":"00000000-0000-0000-0000-000000000000"}'::jsonb WHERE id=?`, jobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := setup.RequeueMatchingApplyOperation(ctx, id, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil, false); err == nil {
		t.Fatal("explicit retry accepted an unrelated delivery")
	}
	setState("running", "working", "discarded")
	if _, err := setup.RequeueMatchingApplyOperation(ctx, id, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil, true); err != nil {
		t.Fatalf("startup recovery should ignore invalid delivery: %v", err)
	}
	var state string
	if err := db.NewRaw(`SELECT state FROM river_job WHERE id=?`, jobID).Scan(ctx, &state); err != nil || state != "discarded" {
		t.Fatalf("invalid delivery was modified: state=%s err=%v", state, err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET args=jsonb_build_object('operation_id', ?::text) WHERE id=?`, id.String(), jobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome) VALUES (?,?,'applied')`, id, fixture.group.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := setup.RecoverMatchingApplyForTerminalJob(ctx, client, jobID); err != nil {
		t.Fatal(err)
	}
	received, err := setup.GetOperation(ctx, id)
	if err != nil || received.State != "running" {
		t.Fatalf("receipt-backed operation changed: %+v, %v", received, err)
	}
}
