//go:build integration

package testpostgres

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

func TestEmbeddedRiverFixtureReuse(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") != "" {
		t.Skip("fixture reuse requires embedded PostgreSQL")
	}

	// Each serial subtest returns its database before the next LIFO checkout.
	var previous uint32
	var staleURL string
	checkout := func(t *testing.T, wantReuse bool) *bun.DB {
		t.Helper()
		db := OpenMigratedWithRiver(t)
		var oid uint32
		if err := db.NewRaw("SELECT oid FROM pg_database WHERE datname = current_database()").Scan(t.Context(), &oid); err != nil {
			t.Fatal(err)
		}
		if previous != 0 && (oid == previous) != wantReuse {
			t.Fatalf("previous oid %d, current oid %d, want reuse=%t", previous, oid, wantReuse)
		}
		previous = oid
		return db
	}

	t.Run("dirty fixture", func(t *testing.T) {
		db := checkout(t, false)
		staleURL = URL(t, db)
		if _, err := db.ExecContext(t.Context(), `
			DROP FUNCTION IF EXISTS absent_fixture_function();
			SET session_replication_role = replica;
			DELETE FROM provider WHERE code = 'local';
			SELECT setval('river_job_id_seq', 42, true)`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("reset and rename", func(t *testing.T) {
		db := checkout(t, true)
		if URL(t, db) == staleURL {
			t.Fatal("reused fixture retained its URL")
		}
		if conn, err := pgx.Connect(t.Context(), staleURL); err == nil {
			_ = conn.Close(t.Context())
			t.Fatal("stale URL still connects")
		}
		var seeded, called bool
		var value int64
		var role string
		err := db.DB.QueryRowContext(t.Context(), `
			SELECT EXISTS (SELECT FROM provider WHERE code = 'local' AND id = '00000000-0000-4000-8000-000000000001'),
			       last_value, is_called, current_setting('session_replication_role')
			FROM river_job_id_seq`).Scan(&seeded, &value, &called, &role)
		if err != nil {
			t.Fatal(err)
		}
		if !seeded || value != 1 || called || role != "origin" {
			t.Fatalf("after reset: local=%t last_value=%d is_called=%t role=%s", seeded, value, called, role)
		}
		var pgErr *pgconn.PgError
		if _, err := db.ExecContext(t.Context(), "SELECT lastval()"); !errors.As(err, &pgErr) || pgErr.Code != "55000" {
			t.Fatalf("expected undefined lastval in the new session, got %v", err)
		}
		if _, err := db.ExecContext(t.Context(), "SET event_triggers = off; CREATE TABLE reuse_probe (id integer)"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("reject DDL", func(t *testing.T) {
		db := checkout(t, false)
		var name string
		if err := db.NewRaw("SELECT current_database()").Scan(t.Context(), &name); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), "ALTER DATABASE "+quoteIdentifier(name)+" SET work_mem = '7MB'"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("reject database setting", func(t *testing.T) {
		db := checkout(t, false)
		var name string
		if err := db.NewRaw("SELECT current_database()").Scan(t.Context(), &name); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), "ALTER ROLE CURRENT_USER IN DATABASE "+quoteIdentifier(name)+" SET search_path = pg_catalog"); err != nil {
			t.Fatal(err)
		}
	})
	parent := t
	t.Run("reject role setting", func(t *testing.T) {
		db := checkout(t, false)
		conn, err := pgx.Connect(t.Context(), URL(t, db))
		if err != nil {
			t.Fatal(err)
		}
		// Keep the independent session open across fixture cleanup.
		parent.Cleanup(func() { _ = conn.Close(context.Background()) })
	})
	t.Run("reject connected database", func(t *testing.T) {
		checkout(t, false)
	})
}
