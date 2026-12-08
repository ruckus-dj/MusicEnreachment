//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLegacyDurableMatchingApplyReceiptBoundaryPostgreSQL(t *testing.T) {
	for _, priorReceipt := range []bool{false, true} {
		name := "pending"
		if priorReceipt {
			name = "committed receipt"
		}
		t.Run(name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := context.Background()
			fixture := newIncomingMatchFixture(t, ctx, db)
			candidates := persistence.NewIncomingMatchCandidateRepository(db)
			evaluation := fixture.evaluation([]persistence.IncomingMatchCandidate{
				fixture.candidate(fixture.memberA, .95), fixture.candidate(fixture.memberB, .95),
			})
			evaluation.Groups[0].Evidence = matchingApplyEvidence(t, fixture, fixture.trackID)
			if err := candidates.Replace(ctx, evaluation); err != nil {
				t.Fatal(err)
			}
			header, _ := mustIncomingMatchResult(t, ctx, candidates, fixture.group.ID)
			setup := persistence.NewSetupManagerRepository(db)
			parent, operationID := uuid.New(), uuid.New()
			finished := time.Now().UTC()
			if err := setup.CreateOperation(ctx, &persistence.Operation{ID: parent, Kind: "matching_evaluation_v1", State: "succeeded", Stage: "complete", InputSnapshot: json.RawMessage(`{}`), FinishedAt: &finished}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state,execution_epoch)
				SELECT ?,?,?,?,'{}'::jsonb,revision,?,?,'incoming-match-integration','matching-rapidfuzz-v1','succeeded',1 FROM incoming_grouping_state WHERE singleton=true`,
				parent, parent, "cutoff-"+parent.String(), make([]byte, 32), fixture.groupingEpoch, fixture.source).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation) VALUES (?,?,?,1)`, parent, fixture.group.ID, fixture.group.Revision).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`INSERT INTO incoming_matching_generation(group_id,high_water,current_run_id) VALUES (?,1,?) ON CONFLICT(group_id) DO UPDATE SET high_water=1,current_run_id=EXCLUDED.current_run_id`, fixture.group.ID, parent).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			intent, err := json.Marshal(map[string]any{"schema_version": 1, "parent_run_id": parent, "group_id": fixture.group.ID, "evaluation_revision": header.EvaluationRevision, "execution_epoch": 1})
			if err != nil {
				t.Fatal(err)
			}
			operation := &persistence.Operation{ID: operationID, Kind: persistence.MatchingApplyOperationKind, State: "queued", Stage: "queued", InputSnapshot: intent}
			if err := setup.CreateOperationAndEnqueue(ctx, operation, openScanEnqueueRiver(t, db), persistence.MatchingApplyOperationArgs{OperationID: operationID}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`INSERT INTO matching_apply_request(group_id,parent_run_id,evaluation_revision,apply_operation_id) VALUES (?,?,?,?)`, fixture.group.ID, parent, header.EvaluationRevision, operationID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if priorReceipt {
				if _, err := db.NewRaw(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome) VALUES (?,?,'applied')`, operationID, fixture.group.ID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.NewRaw(`UPDATE operation SET provider_execution_epoch=1,provider_delivery_claimed_at=now() WHERE id=?`, operationID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			changed, err := setup.ApplyMatchingOperation(ctx, operationID, *operation.RiverJobID, 1)
			if err == nil || changed {
				t.Fatalf("deliver legacy apply: changed=%v err=%v", changed, err)
			}
			got, err := setup.GetOperation(ctx, operationID)
			if err != nil || got.State != "queued" || got.Stage != "queued" {
				t.Fatalf("rejected operation=%v err=%v", got, err)
			}
			var count int
			if err := db.NewRaw(`SELECT count(*) FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, fixture.provider, fixture.releaseID).Scan(ctx, &count); err != nil || count != 0 {
				t.Fatalf("materialized releases=%d err=%v", count, err)
			}
			want := 0
			if priorReceipt {
				want = 1
			}
			if err := db.NewRaw(`SELECT count(*) FROM matching_apply_receipt WHERE apply_operation_id=?`, operationID).Scan(ctx, &count); err != nil || count != want {
				t.Fatalf("receipts=%d want=%d err=%v", count, want, err)
			}
		})
	}
}
