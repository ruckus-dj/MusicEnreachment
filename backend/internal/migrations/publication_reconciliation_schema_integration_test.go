//go:build integration

package migrations_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestBaselineDoesNotInstallRetiredPublicationDeliveries(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	if relationName(t, db, "publication_reconciliation_event") != nil {
		t.Fatal("baseline installed the retired publication delivery table")
	}
	for _, name := range []string{"evaluated_generation", "parked_reason", "retry_not_before"} {
		if columnExists(t, db, "publication_reconciliation_request", name) {
			t.Errorf("baseline installed the retired publication parking column %s", name)
		}
	}

	_, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'publication_reconcile_v1','succeeded','finished',
			jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'target_identity','retired'),now())`,
		uuid.New(), uuid.New(), uuid.New())
	if err == nil || !strings.Contains(err.Error(), "operation_kind_check") {
		t.Fatalf("retired publication operation error = %v, want operation kind constraint violation", err)
	}
}
