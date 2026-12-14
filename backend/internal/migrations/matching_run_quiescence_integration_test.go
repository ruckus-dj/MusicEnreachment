//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingRunQuiescenceHasNoActiveOwnerPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigrated(t)
	ctx := context.Background()

	runID := insertUnquiescedMatchingRunTimestampFixture(t, ctx, database)
	var unquiesced bool
	if err := database.NewRaw(`SELECT quiesced_at IS NULL FROM matching_run WHERE id=?`, runID).Scan(ctx, &unquiesced); err != nil || !unquiesced {
		t.Fatalf("new run unquiesced=%t, err=%v", unquiesced, err)
	}
	if _, err := database.NewRaw(`UPDATE matching_run SET quiesced_at=transaction_timestamp() WHERE id=?`, runID).Exec(ctx); err != nil {
		t.Fatalf("seed quiesced run: %v", err)
	}
	if _, err := database.NewRaw(`UPDATE matching_run
		SET active_river_job_id=1,active_river_attempt=1,active_execution_epoch=1 WHERE id=?`, runID).Exec(ctx); err == nil ||
		!strings.Contains(err.Error(), "matching_run_quiescence_has_no_active_owner") {
		t.Fatalf("give a quiesced run an active owner: %v; want an ownership constraint error", err)
	}
}

func insertUnquiescedMatchingRunTimestampFixture(t *testing.T, ctx context.Context, database *bun.DB) uuid.UUID {
	t.Helper()
	runID := uuid.New()
	providerID, sourceID := uuid.New(), uuid.New()
	configuration := "quiescence-timestamp-fixture"
	if _, err := database.NewRaw(`INSERT INTO provider(id,code) VALUES (?,?)`, providerID, "migration-test-"+providerID.String()).Exec(ctx); err != nil {
		t.Fatalf("insert matching provider: %v", err)
	}
	if _, err := database.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,?,?,?)`,
		sourceID, providerID, "migration-test", "https://example.invalid", configuration).Exec(ctx); err != nil {
		t.Fatalf("insert matching provider source: %v", err)
	}
	if _, err := database.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,created_at,updated_at)
		VALUES (?, 'matching_evaluation_v1','running','evaluating','{}'::jsonb,1,now(),now())`, runID).Exec(ctx); err != nil {
		t.Fatalf("insert matching operation: %v", err)
	}
	if _, err := database.NewRaw(`INSERT INTO matching_run(
			id,operation_id,plan_admission_key,plan_digest,immutable_plan,grouping_revision,grouping_epoch,
			provider_source_id,provider_configuration_identity,policy_version,state,fence_version
		) VALUES (?,?,?,?, '{}'::jsonb,0,0,?,?,?,'queued',2)`, runID, runID, "migration-test-"+runID.String(),
		make([]byte, 32), sourceID, configuration, "migration-test-policy").Exec(ctx); err != nil {
		t.Fatalf("insert unquiesced version-2 matching run: %v", err)
	}
	return runID
}
