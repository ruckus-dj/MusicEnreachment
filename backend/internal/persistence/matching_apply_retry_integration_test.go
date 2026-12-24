//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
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
	candidates := persistence.NewIncomingMatchCandidateRepository(db)
	if err := candidates.Replace(ctx, fixture.evaluation(nil)); err != nil {
		t.Fatal(err)
	}
	header, _ := mustIncomingMatchResult(t, ctx, candidates, fixture.group.ID)
	if header.ResultKind != persistence.MatchingProviderFencedResultKind {
		t.Fatalf("replacement result_kind = %q, want %q", header.ResultKind, persistence.MatchingProviderFencedResultKind)
	}
	witness, err := json.Marshal(persistence.CurrentArtistInputV1{
		ReleaseIDs: fixture.releaseKeys, ActiveGroupRevision: fixture.group.Revision,
		TargetSHA256: strings.Repeat("a", 64), EffectiveGraphSHA256: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET result_kind=?,calc_order=nextval('incoming_match_calculation_start_seq'),
		current_artist_input=?::jsonb,fence_version=3,target_run_id=?,provider_fences=NULL,
		provider_snapshot_revision=NULL,cache_key=NULL,cache_revision=NULL WHERE group_id=?`,
		persistence.MatchingArtistCurrentResultKind, string(witness), parentID, fixture.group.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(map[string]any{
		"schema_version": persistence.CurrentArtistApplySchemaVersion, "mode": persistence.MatchingArtistCurrentResultKind,
		"apply_operation_id": id, "parent_run_id": parentID, "group_id": fixture.group.ID, "evaluation_revision": header.EvaluationRevision,
	})
	if err != nil {
		t.Fatal(err)
	}
	op := &persistence.Operation{ID: id, Kind: persistence.MatchingApplyOperationKind, State: "queued", Stage: "queued", InputSnapshot: snapshot}
	if err := setup.CreateOperationAndEnqueue(ctx, op, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_apply_request(group_id,parent_run_id,evaluation_revision,apply_operation_id,schema_version)
		VALUES (?,?,?,?,?)`, fixture.group.ID, parentID, header.EvaluationRevision, id, persistence.CurrentArtistApplySchemaVersion).Exec(ctx); err != nil {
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
	setRevision := func(revision string) {
		t.Helper()
		if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET evaluation_revision=? WHERE group_id=?`, revision, fixture.group.ID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setRevision("newer-current-result")
	if got, err := setup.RequeueMatchingApplyOperation(ctx, id, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil, false); got != nil || !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("retry accepted superseded result: operation=%+v err=%v", got, err)
	}
	assertState("discarded", op.Attempt, true)
	setRevision(header.EvaluationRevision)
	if got, err := setup.RequeueMatchingApplyOperation(ctx, id, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil, false); err != nil || got == nil {
		t.Fatalf("retry did not accept current result: operation=%+v err=%v", got, err)
	}
	assertState("available", op.Attempt+1, false)
	setState("running", "deferred:tool_installation", "discarded")
	deferred, err := setup.GetOperation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	lostJobID := jobID
	if _, err := db.NewRaw(`DELETE FROM river_job WHERE id=?`, lostJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	setRevision("newer-current-result")
	if err := setup.RecoverUndeliveredMatchingApplies(ctx, client); err != nil {
		t.Fatal(err)
	}
	recovered, err := setup.GetOperation(ctx, id)
	if err != nil || recovered.RiverJobID == nil || *recovered.RiverJobID == lostJobID {
		t.Fatalf("lost deferred delivery was not replaced: operation=%+v err=%v", recovered, err)
	}
	jobID = *recovered.RiverJobID
	if recovered.State != "queued" || recovered.ProviderExecutionEpoch <= deferred.ProviderExecutionEpoch ||
		string(recovered.InputSnapshot) != string(deferred.InputSnapshot) {
		t.Fatalf("recovery did not reset the execution fence: %+v", recovered)
	}
	if err := setup.RecoverMatchingApplyForTerminalJob(ctx, client, lostJobID); err != nil {
		t.Fatal(err)
	}
	assertState("available", op.Attempt+1, false)
	// A normal lost delivery (not a tool deferral) also uses the exact durable
	// apply request, even if a newer evaluation now needs separate confirmation.
	setState("running", "working", "running")
	setRevision("newer-current-result")
	lostJobID = jobID
	if _, err := db.NewRaw(`DELETE FROM river_job WHERE id=?`, lostJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := setup.RecoverMatchingApplyForTerminalJob(ctx, client, lostJobID); err != nil {
		t.Fatal(err)
	}
	replacement, err := setup.GetOperation(ctx, id)
	if err != nil || replacement.RiverJobID == nil || *replacement.RiverJobID == lostJobID ||
		string(replacement.InputSnapshot) != string(recovered.InputSnapshot) {
		t.Fatalf("recovery did not redeliver the unchanged apply intent: operation=%+v err=%v", replacement, err)
	}
	jobID = *replacement.RiverJobID
	assertState("available", op.Attempt+1, false)
	setRevision(header.EvaluationRevision)
	setState("failed", "failed", "discarded")
	if _, err := db.NewRaw(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome) VALUES (?,?,'applied')`, id, fixture.group.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := setup.RequeueMatchingApplyOperation(ctx, id, client, persistence.MatchingApplyOperationArgs{OperationID: id}, nil, false); err == nil {
		t.Fatal("retry accepted a settled current apply")
	}
	assertState("discarded", op.Attempt+1, true)
}
