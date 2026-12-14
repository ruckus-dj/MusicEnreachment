//go:build integration

package migrations_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestOperationDiagnosticRevisionUpgradeAndRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, providerDeliveryResultMigration)

	const insertOperation = `INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_apply_v1','succeeded','succeeded','{}',now())`
	existingID, newID := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, insertOperation, existingID); err != nil {
		t.Fatalf("insert operation before upgrade: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation_delivery_diagnostic
		(operation_id,operation_attempt,river_job_id,river_attempt,river_attempted_at,business_failed,terminal_failure,facts)
		VALUES (?,1,7,2,now(),false,true,'{"reference":"d1_00000000000000000000000000000001"}')`, existingID); err != nil {
		t.Fatalf("insert diagnostic before upgrade: %v", err)
	}
	readDiagnostic := func() string {
		t.Helper()
		var value string
		err := db.NewRaw(`SELECT to_jsonb(d)::text FROM operation_delivery_diagnostic d WHERE operation_id=?`, existingID).
			Scan(ctx, &value)
		if err != nil {
			t.Fatalf("read retained diagnostic: %v", err)
		}
		return value
	}
	originalDiagnostic := readDiagnostic()

	applyMigrationsThrough(t, db, operationDiagnosticRevisionMigration)
	if _, err := db.ExecContext(ctx, insertOperation, newID); err != nil {
		t.Fatalf("insert operation after upgrade: %v", err)
	}
	assertRevision := func(id uuid.UUID, want int64) {
		t.Helper()
		var revision int64
		err := db.NewRaw(`SELECT delivery_diagnostic_revision FROM operation WHERE id=?`, id).Scan(ctx, &revision)
		if err != nil || revision != want {
			t.Fatalf("operation %s diagnostic revision = %d, %v; want %d", id, revision, err, want)
		}
	}
	assertRevision(existingID, 0)
	assertRevision(newID, 0)
	if got := readDiagnostic(); got != originalDiagnostic {
		t.Fatalf("diagnostic changed on upgrade: got %s, want %s", got, originalDiagnostic)
	}

	const updateRevision = `UPDATE operation SET delivery_diagnostic_revision=? WHERE id=?`
	for _, invalid := range []struct {
		name  string
		value any
		code  string
	}{
		{name: "negative", value: -1, code: "23514"},
		{name: "null", value: nil, code: "23502"},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, updateRevision, invalid.value, existingID)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != invalid.code {
				t.Fatalf("invalid revision error = %v; want SQLSTATE %s", err, invalid.code)
			}
		})
	}

	const positiveRevision int64 = 1 << 32
	if _, err := db.ExecContext(ctx, updateRevision, positiveRevision, existingID); err != nil {
		t.Fatalf("set nonzero bigint revision: %v", err)
	}
	assertRevision(existingID, positiveRevision)

	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("roll back nonzero diagnostic revision: %v", err)
	}
	assertMigrationGroup(t, group, []string{operationDiagnosticRevisionMigration}, "rolled back")
	if columnExists(t, db, "operation", "delivery_diagnostic_revision") {
		t.Fatal("diagnostic revision column remains after rollback")
	}
	if got := readDiagnostic(); got != originalDiagnostic {
		t.Fatalf("diagnostic changed on rollback: got %s, want %s", got, originalDiagnostic)
	}
}
