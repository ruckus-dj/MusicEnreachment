//go:build integration

package main

import (
	"os"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMain(m *testing.M) {
	os.Exit(testpostgres.Run(m))
}

func TestRollbackCommandPreservesRiverAndDoesNotReapply(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	if _, err := db.ExecContext(ctx, `CREATE TABLE river_job (id bigint PRIMARY KEY, state text NOT NULL, kind text NOT NULL DEFAULT 'fixture', args jsonb)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO river_job(id,state) VALUES(1,'available')`); err != nil {
		t.Fatal(err)
	}
	output, err := runServerCommand(t, testpostgres.URL(t, db), "migrate", "rollback")
	if err != nil {
		t.Fatalf("rollback command: %v\n%s", err, output)
	}
	var appSchemaPresent bool
	if err := db.NewRaw(`SELECT to_regclass('public.app_setting') IS NOT NULL`).Scan(ctx, &appSchemaPresent); err != nil || appSchemaPresent {
		t.Fatalf("application schema still present after rollback: %t, %v", appSchemaPresent, err)
	}
	var applied int
	if err := db.NewRaw(`SELECT count(*) FROM bun_migrations`).Scan(ctx, &applied); err != nil || applied != 0 {
		t.Fatalf("application history after rollback: %d, %v", applied, err)
	}
	var riverState string
	if err := db.NewRaw(`SELECT state FROM river_job WHERE id=1`).Scan(ctx, &riverState); err != nil || riverState != "available" {
		t.Fatalf("River data after rollback: %q, %v", riverState, err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("reapply application migrations: %v", err)
	}
}
