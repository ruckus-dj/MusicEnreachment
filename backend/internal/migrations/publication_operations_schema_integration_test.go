//go:build integration

package migrations_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestPublicationOperationSnapshotAndNamespaceConstraintsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	snapshot := map[string]any{"version": 1, "position_id": uuid.New(), "output_epoch": uuid.New(), "intent_kind": "audio"}
	snapshot["source_id"] = "x"
	bad, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
		VALUES (?,'publish_track_v1','queued','queued',?::jsonb)`, uuid.New(), string(bad)); err == nil || !strings.Contains(err.Error(), "operation_publication_snapshot_check") {
		t.Fatalf("source-bearing snapshot constraint = %v", err)
	}
	delete(snapshot, "source_id")
	valid, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,target_installation_id)
		VALUES (?,'publish_track_v1','queued','queued',?::jsonb,?)`, uuid.New(), string(valid), uuid.New()); err == nil || !strings.Contains(err.Error(), "operation_source_analysis_target_shape") {
		t.Fatalf("publication tools target constraint = %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id,directory_scope_key)
		VALUES (?,?,decode(repeat('01',32),'hex'),'key','file','file',?, 'dir')`, uuid.New(), uuid.New(), uuid.New()); err == nil || !strings.Contains(err.Error(), "publication_namespace_claim_owner_scope_check") {
		t.Fatalf("file namespace owner constraint = %v", err)
	}
}

func TestPublicationOperationContractRollbackRequiresSettlementPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.Open(t)
	testpostgres.Reset(t, db)
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	id := uuid.New()
	summary, err := json.Marshal(map[string]any{"version": 1, "position_id": uuid.NewString(), "output_epoch": uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'cleanup_publication_sources_v1','succeeded','complete',?::jsonb,now())`, id, string(summary)).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("unsafe operation contract rollback with live publication state succeeded")
	}
	if _, err := db.NewRaw(`DELETE FROM operation WHERE id=?`, id).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, currentMigrationNames, "rolled back publication operation contract")
}
