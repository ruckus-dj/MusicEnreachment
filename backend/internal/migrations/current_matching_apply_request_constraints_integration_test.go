//go:build integration

package migrations_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCurrentMatchingApplyRequestConstraintsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	runID, _ := insertMatchingCurrentSchemaScope(t, ctx, db)
	groupID := uuid.New()
	newOperation := func(t *testing.T) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
			VALUES (?,'matching_apply_v1','succeeded','applied','{}',now())`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	insert := func(id uuid.UUID, revision string, version int) error {
		_, err := db.ExecContext(ctx, `INSERT INTO matching_apply_request
			(group_id,parent_run_id,evaluation_revision,apply_operation_id,schema_version)
			VALUES (?,?,?,?,?)`, groupID, runID, revision, id, version)
		return err
	}
	request := newOperation(t)
	if err := insert(request, "current-revision", 3); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		revision   string
		version    int
		constraint string
	}{
		{"duplicate revision", "current-revision", 3, "matching_apply_request_group_id_evaluation_revision_key"},
		{"empty revision", "", 3, "matching_apply_request_evaluation_revision_check"},
		{"obsolete format 1", "obsolete-v1", 1, "matching_apply_request_schema_version"},
		{"obsolete format 2", "obsolete-v2", 2, "matching_apply_request_schema_version"},
		{"unknown format", "unknown", 4, "matching_apply_request_schema_version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := insert(newOperation(t), tc.revision, tc.version)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.ConstraintName != tc.constraint {
				t.Fatalf("insert request: got %v, want constraint %s", err, tc.constraint)
			}
		})
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome)
		VALUES (?,?,'applied')`, newOperation(t), groupID); err == nil {
		t.Fatal("receipt without an apply request was accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome)
		VALUES (?,?,'applied')`, request, groupID); err != nil {
		t.Fatal(err)
	}
	// The application only inserts receipts. A second delivery cannot
	// insert another outcome for the same operation.
	_, err := db.ExecContext(ctx, `INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome)
		VALUES (?,?,'stale')`, request, groupID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "matching_apply_receipt_pkey" {
		t.Fatalf("second receipt: got %v, want matching_apply_receipt_pkey", err)
	}
}
