package testpostgres

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

// RunWithReuse opts a package into recycling embedded migrated databases.
// Empty databases and external servers always follow the ordinary lifecycle.
func RunWithReuse(m *testing.M) int {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		process.recycle = true
	}
	return Run(m)
}

type fixturePool struct {
	mu    sync.Mutex
	idle  []string
	reset string
	check string
}

var reused, retired atomic.Int64

func (p *fixturePool) put(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.idle = append(p.idle, name)
}

func (p *fixturePool) take() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.idle) == 0 {
		return ""
	}
	last := len(p.idle) - 1
	name := p.idle[last]
	p.idle = p.idle[:last]
	return name
}

// Compare the local catalogs with the template, including functions, ACLs,
// triggers, schemas and large objects. A fresh embedded cluster never wraps
// XIDs during a suite. Every new or replaced tuple has a later xmin than
// the template, and a deletion without replacement lowers the row count.
// Unlike event triggers this also covers sessions with event_triggers off
// and does not invalidate a database on a no-op DROP IF EXISTS.
// age() avoids formatting every xid on every checkout. Frozen tuples retain
// their original raw xmin in PG18. Compare against the template exactly,
// including empty catalogs. Return the first mismatch for diagnostics.
const catalogChecks = `
SELECT 'CASE ' || string_agg(format(
    'WHEN (SELECT count(*) <> %s OR min(age(xmin)) IS DISTINCT FROM age(%L::xid) FROM pg_catalog.%I) THEN %L',
    n, latest, name, name), ' ' ORDER BY n) || ' ELSE '''' END'
FROM (`

// A heap with no pages cannot contain a visible row. Avoid planning DELETE
// for untouched tables. Estimates and asynchronous statistics are unsuitable.
const deletePopulated = `
SELECT coalesce(string_agg(format('DELETE FROM ONLY public.%I;', relname), ' '), '')
FROM pg_catalog.pg_class
WHERE relnamespace = to_regnamespace('public') AND relkind = 'r'
  AND pg_relation_size(oid) > 0`

func (p *fixturePool) prepare(db *bun.DB) error {
	ctx := context.Background()
	reset, err := fixtureResetSQL(ctx, db)
	if err != nil {
		return err
	}
	var inventory string
	err = db.DB.QueryRowContext(ctx, `
		SELECT string_agg(format(
		    'SELECT %L AS name, count(*) AS n, max(xmin::text::bigint) AS latest FROM pg_catalog.%I',
		    relname, relname), ' UNION ALL ')
		FROM pg_class
		WHERE relnamespace = 'pg_catalog'::regnamespace AND relkind = 'r' AND NOT relisshared`).Scan(&inventory)
	if err != nil {
		return err
	}
	var check string
	if err := db.DB.QueryRowContext(ctx, catalogChecks+inventory+") AS catalogs").Scan(&check); err != nil {
		return err
	}
	p.check = "SELECT " + check + ", (" + deletePopulated + ")"
	p.reset = reset + "COMMIT; DISCARD SEQUENCES;"
	return nil
}

// A new clone cannot undo cluster-wide role changes. Fail the suite instead
// of issuing more fixtures with different permissions or defaults. Only
// compare row versions, never read credentials into the test process.
const roleVersions = `
SELECT ROW(
    (SELECT array_agg(xmin ORDER BY oid) FROM pg_authid),
    (SELECT array_agg(xmin ORDER BY oid) FROM pg_auth_members),
    (SELECT array_agg(xmin ORDER BY setrole) FROM pg_db_role_setting WHERE setdatabase = 0)
)::text`

func checkRoles(ctx context.Context, admin *bun.DB) error {
	var versions string
	if err := admin.DB.QueryRowContext(ctx, roleVersions).Scan(&versions); err != nil {
		return err
	}
	if versions != process.roles {
		return errors.New("embedded fixture changed cluster-wide PostgreSQL roles or settings")
	}
	return nil
}

// Database attributes and per-database role settings are shared catalogs,
// outside the local catalog snapshot. Check them before opening any session
// with potentially changed defaults. Never terminate a leftover client.
const databaseState = `
SELECT d.datallowconn AND NOT d.datistemplate AND d.datconnlimit = -1
   AND d.datdba = t.datdba AND d.dattablespace = t.dattablespace AND d.datacl IS NULL
   AND NOT EXISTS (SELECT FROM pg_db_role_setting WHERE setdatabase = d.oid)
   AND NOT EXISTS (SELECT FROM pg_shdescription WHERE classoid = 'pg_database'::regclass AND objoid = d.oid)
   AND NOT EXISTS (SELECT FROM pg_shseclabel WHERE classoid = 'pg_database'::regclass AND objoid = d.oid)
   AND NOT EXISTS (SELECT FROM pg_prepared_xacts WHERE database = d.datname),
   EXISTS (SELECT FROM pg_stat_activity WHERE datid = d.oid)
FROM pg_database d, pg_database t WHERE d.datname = $1 AND t.datname = $2`

// RENAME takes an exclusive database lock and refuses active backends. It
// fences late reconnects using an old URL before we inspect or reset rows.
func renameIdle(ctx context.Context, admin *bun.DB, old, name, template string) (bool, error) {
	// Closing the last socket can precede backend exit by a few milliseconds.
	for attempt := 0; ; attempt++ {
		var ok, busy bool
		if err := admin.DB.QueryRowContext(ctx, databaseState, old, template).Scan(&ok, &busy); err != nil || !ok {
			return false, err
		}
		if !busy {
			break
		}
		if attempt == 7 {
			return false, nil
		}
		time.Sleep(time.Millisecond << attempt)
	}
	_, err := admin.ExecContext(ctx, "ALTER DATABASE "+quoteIdentifier(old)+" RENAME TO "+quoteIdentifier(name))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55006" {
			return false, nil
		}
		return false, err
	}
	unregisterResource(old)
	registerResource(name)
	// A last connection could have committed ALTER DATABASE and exited
	// between the first check and the exclusive lock acquired by RENAME.
	var ok, busy bool
	err = admin.DB.QueryRowContext(ctx, databaseState, name, template).Scan(&ok, &busy)
	return ok && !busy, err
}

func (p *fixturePool) acquire(t *testing.T, admin *bun.DB, name, template string, span *fixtureSpan) *bun.DB {
	t.Helper()
	old := p.take()
	if old == "" {
		return nil
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	ok, err := renameIdle(ctx, admin, old, name, template)
	span.record("rename", time.Since(start), err)
	if err != nil {
		t.Fatalf("rename idle fixture: %v", err)
	}
	if !ok {
		span.record("retired_database", 0, nil)
		retired.Add(1)
		return nil
	}
	db, err := openPool(databaseURL(t, name))
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	var mismatch, deletes string
	err = db.DB.QueryRowContext(ctx, p.check).Scan(&mismatch, &deletes)
	ok = mismatch == ""
	if !ok {
		span.record("retired_"+mismatch, 0, nil)
	}
	span.record("catalog_and_connect", time.Since(start), err)
	if err == nil && ok {
		start = time.Now()
		_, err = db.DB.ExecContext(ctx, "BEGIN; SET LOCAL session_replication_role = replica; "+deletes+p.reset)
		span.record("restore", time.Since(start), err)
	}
	if err != nil || !ok {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("close retired fixture: %v", closeErr)
		}
		if err != nil {
			t.Fatalf("restore fixture: %v", err)
		}
		retired.Add(1)
		return nil
	}
	reused.Add(1)
	return db
}
