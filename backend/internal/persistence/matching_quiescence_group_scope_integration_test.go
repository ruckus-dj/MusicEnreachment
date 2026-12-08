//go:build integration

package persistence

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// TestObsoleteMatchingQuiescenceCandidateQueryScopesGroupsPostgreSQL verifies
// that the normal reconciliation hook can reuse the obsolete-run proof without
// turning every event into a full historical sweep. The test intentionally
// exercises only the candidate predicate; the per-candidate transaction keeps
// its own active-owner and grouping freshness guards.
func TestObsoleteMatchingQuiescenceCandidateQueryScopesGroupsPostgreSQL(t *testing.T) {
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
		runID   uuid.UUID
		groupID uuid.UUID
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
		return obsoleteRun{runID: runID, groupID: groupID}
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
}
