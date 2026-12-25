package testpostgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/uptrace/bun"
)

// fixtureResetSQL snapshots the migrated template. The caller replays the
// statements in a transaction with session_replication_role set to replica.
func fixtureResetSQL(ctx context.Context, db *bun.DB) (string, error) {
	var relations []struct {
		Name        string
		IsSequence  bool
		Columns     string
		Expressions string
	}
	// Only physical tables own rows. Reading each with ONLY also avoids
	// counting inherited rows twice.
	err := db.NewRaw(`
		SELECT format('%I.%I', n.nspname, c.relname) AS name,
		       c.relkind = 'S' AS is_sequence,
		       coalesce(string_agg(quote_ident(a.attname), ', ' ORDER BY a.attnum), '') AS columns,
		       coalesce(string_agg(format('quote_nullable(t.%I)', a.attname),
		                           ' || '', '' || ' ORDER BY a.attnum) FILTER (WHERE a.attname IS NOT NULL), '') AS expressions
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0
		  AND NOT a.attisdropped AND a.attgenerated = ''
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'S')
		GROUP BY n.nspname, c.relname, c.relkind
		ORDER BY is_sequence, c.relname`).Scan(ctx, &relations)
	if err != nil {
		return "", fmt.Errorf("list fixture relations: %w", err)
	}

	var restore strings.Builder
	for _, relation := range relations {
		name := relation.Name
		if relation.IsSequence {
			// pg_sequences omits is_called, including for unused sequences.
			var statement string
			err := db.DB.QueryRowContext(ctx, `
				SELECT format('SELECT pg_catalog.setval(%L, %s, %L);', $1::text, last_value, is_called)
				FROM `+name, name).Scan(&statement)
			if err != nil {
				return "", fmt.Errorf("snapshot sequence %s: %w", name, err)
			}
			restore.WriteString(statement + "\n")
			continue
		}

		if relation.Columns == "" {
			var count int64
			if err := db.DB.QueryRowContext(ctx, "SELECT count(*) FROM ONLY "+name).Scan(&count); err != nil {
				return "", fmt.Errorf("count fixture rows in %s: %w", name, err)
			}
			for range count {
				fmt.Fprintf(&restore, "INSERT INTO %s DEFAULT VALUES;\n", name)
			}
			continue
		}

		query := fmt.Sprintf(`
			SELECT coalesce(string_agg('(' || %s || ')', ', '), '')
			FROM ONLY %s AS t`, relation.Expressions, name)
		var values string
		if err := db.DB.QueryRowContext(ctx, query).Scan(&values); err != nil {
			return "", fmt.Errorf("snapshot fixture rows in %s: %w", name, err)
		}
		if values != "" {
			fmt.Fprintf(&restore, "INSERT INTO %s (%s) OVERRIDING SYSTEM VALUE VALUES %s;\n",
				name, relation.Columns, values)
		}
	}
	return restore.String(), nil
}
