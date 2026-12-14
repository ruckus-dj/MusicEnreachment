package testpostgres

import (
	"testing"

	"github.com/uptrace/bun"
)

// CheckRoutineInventory captures user routines and non-internal triggers before
// application setup. The returned check reports additions, including any on
// independently managed River tables.
func CheckRoutineInventory(t *testing.T, db *bun.DB) func(string) {
	t.Helper()
	before := catalogRoutinesAndTriggers(t, db)
	return func(stage string) {
		t.Helper()
		for key, description := range catalogRoutinesAndTriggers(t, db) {
			if _, existed := before[key]; !existed {
				t.Errorf("unexpected application routine or trigger after %s: %s", stage, description)
			}
		}
	}
}

func catalogRoutinesAndTriggers(t *testing.T, db *bun.DB) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `
		SELECT 'routine:' || p.oid::text, p.oid::regprocedure::text
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
		  AND NOT EXISTS (
		    SELECT 1 FROM pg_depend d
		    WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid
		      AND d.deptype = 'e'
		  )
		UNION ALL
		SELECT 'trigger:' || t.oid::text,
		       format('%I.%I on %I.%I', n.nspname, t.tgname, n.nspname, c.relname)
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT t.tgisinternal
		  AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
		  AND NOT EXISTS (
		    SELECT 1 FROM pg_depend d
		    WHERE d.classid = 'pg_trigger'::regclass AND d.objid = t.oid
		      AND d.deptype = 'e'
		  )`)
	if err != nil {
		t.Fatalf("query routine and trigger inventory: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close routine and trigger inventory: %v", err)
		}
	}()
	objects := make(map[string]string)
	for rows.Next() {
		var key, description string
		if err := rows.Scan(&key, &description); err != nil {
			t.Fatalf("scan routine and trigger inventory: %v", err)
		}
		objects[key] = description
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read routine and trigger inventory: %v", err)
	}
	return objects
}
