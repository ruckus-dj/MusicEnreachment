//go:build integration

package persistence

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestObsoleteMatchingQuiescenceGroupScopeAndRetirementPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	providerID, sourceID := uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO provider(id,code) VALUES(?,?)`, providerID, "quiescence-scope-"+providerID.String()).Exec(ctx); err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES(?,?,?,?,?)`, sourceID, providerID, "quiescence-scope", "https://musicbrainz.example/ws/2", "quiescence-scope-identity").Exec(ctx); err != nil {
		t.Fatalf("insert provider source: %v", err)
	}

	type obsoleteRun struct {
		runID       uuid.UUID
		groupID     uuid.UUID
		operationID uuid.UUID
	}
	insertObsoleteRun := func() obsoleteRun {
		t.Helper()
		runID, operationID, groupID := uuid.New(), uuid.New(), uuid.New()
		if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES(?,'matching_evaluation_v1','queued','waiting_provider','{}'::jsonb)`, operationID).Exec(ctx); err != nil {
			t.Fatalf("insert matching operation: %v", err)
		}
		if _, err := db.NewRaw(`INSERT INTO matching_run(
			id,operation_id,plan_admission_key,plan_digest,immutable_plan,grouping_revision,
			grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state,fence_version)
			VALUES(?,?,?,?, '{}'::jsonb,1,1,?,?,'matching-rapidfuzz-v1','queued',2)`,
			runID, operationID, "quiescence-scope-"+runID.String(), make([]byte, 32), sourceID, "quiescence-scope-identity").Exec(ctx); err != nil {
			t.Fatalf("insert matching run: %v", err)
		}
		if _, err := db.NewRaw(`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase)
			VALUES(?,2,'{}'::jsonb,?, 'admitted')`, runID, make([]byte, 32)).Exec(ctx); err != nil {
			t.Fatalf("insert matching acquisition: %v", err)
		}
		if _, err := db.NewRaw(`INSERT INTO matching_run_target(
			run_id,group_id,captured_group_revision,target_generation,reconciliation_generation)
			VALUES(?,?,?,1,1)`, runID, groupID, "revision-"+groupID.String()).Exec(ctx); err != nil {
			t.Fatalf("insert matching run target: %v", err)
		}
		if _, err := db.NewRaw(`INSERT INTO incoming_matching_generation(
			group_id,high_water,requested_generation,reconciled_generation)
			VALUES(?,2,2,0)`, groupID).Exec(ctx); err != nil {
			t.Fatalf("insert matching generation: %v", err)
		}
		return obsoleteRun{runID: runID, groupID: groupID, operationID: operationID}
	}
	first, second := insertObsoleteRun(), insertObsoleteRun()

	candidates, err := matchingObsoleteQuiescenceCandidateRunIDs(ctx, db, []uuid.UUID{first.groupID, first.groupID})
	if err != nil {
		t.Fatalf("read group-scoped candidates: %v", err)
	}
	if !slices.Equal(candidates, []uuid.UUID{first.runID}) {
		t.Fatalf("group-scoped candidates = %v, want [%s]", candidates, first.runID)
	}
	all, err := matchingObsoleteQuiescenceCandidateRunIDs(ctx, db, nil)
	if err != nil {
		t.Fatalf("read full candidates: %v", err)
	}
	if len(all) != 2 || !slices.Contains(all, first.runID) || !slices.Contains(all, second.runID) {
		t.Fatalf("full candidates = %v, want both obsolete runs", all)
	}

	if _, err := db.NewRaw(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		VALUES (?,0,'admitted','{}','{}','[]')`, first.runID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET state='failed',finished_at=now(),safe_error='fixture failure' WHERE id=?`,
		first.operationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE matching_run SET quiesced_at=transaction_timestamp() WHERE id=?`, first.runID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	repository := NewSetupManagerRepository(db)
	if err := repository.DismissOperation(ctx, first.operationID); err == nil {
		t.Fatal("ordinary dismissal deleted append-only acquisition evidence")
	}
	cutoff := time.Now().Add(time.Hour)
	if err := repository.DeleteObsoleteQuiescedMatchingRuns(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	var proofRetained bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_acquisition_phase WHERE run_id=?)`, first.runID).Scan(ctx, &proofRetained); err != nil || !proofRetained {
		t.Fatalf("recent quiescence proof retained=%t err=%v", proofRetained, err)
	}
	if _, err := db.NewRaw(`UPDATE matching_run SET quiesced_at=transaction_timestamp()-interval '25 hours' WHERE id=?`,
		first.runID).Exec(ctx); err != nil {
		t.Fatalf("age the marked fixture: %v", err)
	}
	if err := repository.DeleteObsoleteQuiescedMatchingRuns(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	var firstRetired, secondRetained bool
	if err := db.NewRaw(`SELECT NOT EXISTS (SELECT 1 FROM operation WHERE id=?)
		AND NOT EXISTS (SELECT 1 FROM matching_acquisition_phase WHERE run_id=?),
		EXISTS (SELECT 1 FROM matching_run WHERE id=?)`, first.operationID, first.runID, second.runID).
		Scan(ctx, &firstRetired, &secondRetained); err != nil || !firstRetired || !secondRetained {
		t.Fatalf("retirement removed expired proof=%t retained unmarked run=%t err=%v", firstRetired, secondRetained, err)
	}
}
