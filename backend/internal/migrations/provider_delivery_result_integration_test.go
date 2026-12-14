//go:build integration

package migrations_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestProviderDeliveryResultUpgradeAndRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, lookupOutcomeMigration)
	_, source := evidenceFixture(t, db)
	id := uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO operation
		(id,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,provider_cache_key,provider_execution_epoch)
		VALUES (?,'provider_release_lookup','running','running','{}',?,'config','release-lookup:fixture',2)`, id, source)

	applyMigrationsThrough(t, db, providerDeliveryResultMigration)
	assertOperation := func(predicate string) {
		t.Helper()
		var ok bool
		if err := db.NewRaw(`SELECT `+predicate+` FROM operation WHERE id=?`, id).Scan(ctx, &ok); err != nil || !ok {
			t.Fatalf("operation did not satisfy %s: %t, %v", predicate, ok, err)
		}
	}
	assertOperation(`provider_result_revision=0 AND provider_result_epoch IS NULL AND provider_result_order IS NULL
		AND provider_result_generation IS NULL AND provider_result_digest IS NULL AND provider_result_kind IS NULL`)

	const update = `UPDATE operation SET `
	const receipt = `provider_result_revision=1,provider_result_epoch=2,provider_result_order=3,
		provider_result_generation=4,provider_result_digest=decode(repeat('ab',32),'hex'),provider_result_kind=?`
	for _, kind := range []string{"response", "discovery", "issue"} {
		exec(update+receipt+` WHERE id=?`, kind, id)
	}
	for _, invalid := range []struct {
		name string
		set  string
	}{
		{"zero revision with data", "provider_result_revision=0"},
		{"negative revision", "provider_result_revision=-1"},
		{"missing epoch", "provider_result_epoch=NULL"},
		{"nonpositive epoch", "provider_result_epoch=0"},
		{"future epoch", "provider_result_epoch=3"},
		{"missing order", "provider_result_order=NULL"},
		{"nonpositive order", "provider_result_order=0"},
		{"missing generation", "provider_result_generation=NULL"},
		{"nonpositive generation", "provider_result_generation=0"},
		{"missing digest", "provider_result_digest=NULL"},
		{"short digest", "provider_result_digest=decode(repeat('ab',31),'hex')"},
		{"missing kind", "provider_result_kind=NULL"},
		{"unknown kind", "provider_result_kind='failure'"},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, update+invalid.set+` WHERE id=?`, id)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.ConstraintName != "operation_provider_result_check" {
				t.Fatalf("invalid result was not rejected by the receipt constraint: %v", err)
			}
		})
	}

	exec(update+`attempt=attempt+1 WHERE id=?`, id)
	exec(update+`provider_execution_epoch=provider_execution_epoch+1 WHERE id=?`, id)
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard retained provider delivery results") {
		t.Fatalf("rollback with retained result = %v", err)
	}
	assertOperation(`state='running' AND attempt=2 AND provider_execution_epoch=3
		AND provider_result_revision=1 AND provider_result_epoch=2 AND provider_result_order=3
		AND provider_result_generation=4 AND provider_result_digest=decode(repeat('ab',32),'hex')
		AND provider_result_kind='issue'`)

	exec(update+`provider_result_revision=0,provider_result_epoch=NULL,provider_result_order=NULL,
		provider_result_generation=NULL,provider_result_digest=NULL,provider_result_kind=NULL WHERE id=?`, id)
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{providerDeliveryResultMigration}, "rolled back")
	assertOperation(`attempt=2 AND provider_execution_epoch=3`)
	var columns int
	if err := db.NewRaw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name='operation' AND column_name LIKE 'provider_result_%'`).Scan(ctx, &columns); err != nil || columns != 0 {
		t.Fatalf("result columns after rollback = %d, %v", columns, err)
	}
}
