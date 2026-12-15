package testpostgres

import (
	"context"
	"fmt"
	"regexp"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

var blockingRead = regexp.MustCompile(`(?i)\b(?:for\s+(?:no\s+key\s+update|update|key\s+share|share)|nowait|pg_(?:try_)?advisory_(?:xact_)?lock(?:_shared)?)\b`)

type optimisticSQL struct {
	t     *testing.T
	count atomic.Int64
}

// CheckOptimisticSQL returns a traced pool to the same fixture database.
// Observe Bun and direct database/sql calls, not concurrent fixture writers.
func CheckOptimisticSQL(t *testing.T, db *bun.DB) *bun.DB {
	t.Helper()
	var name string
	if err := db.NewRaw(`SELECT current_database()`).Scan(t.Context(), &name); err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(databaseURL(t, name))
	if err != nil {
		t.Fatal("cannot configure traced PostgreSQL pool")
	}
	h := &optimisticSQL{t: t}
	config.Tracer = h
	pool := stdlib.OpenDB(*config)
	pool.SetMaxOpenConns(poolMaxOpen)
	traced := bun.NewDB(pool, pgdialect.New())
	t.Cleanup(func() {
		if err := traced.Close(); err != nil {
			t.Error(err)
		}
		if h.count.Load() == 0 {
			t.Error("no application SQL observed")
		}
	})
	return traced
}

func (h *optimisticSQL) TraceQueryStart(ctx context.Context, _ *pgx.Conn, event pgx.TraceQueryStartData) context.Context {
	h.count.Add(1)
	if clause := blockingRead.FindString(event.SQL); clause != "" && !publicationResourceGate(event) {
		h.t.Errorf("blocking read %q", clause)
	}
	return ctx
}

// These gates coordinate destructive root operations, the removal opt-out
// and the native cleanup journal. Reject other advisory keys, including the
// old shared source-mutation gate, even when called through database/sql.
func publicationResourceGate(event pgx.TraceQueryStartData) bool {
	const namespace = int32(0x4d545256)
	switch event.SQL {
	case "SELECT pg_try_advisory_lock($1) AS workspace_cleanup":
		return true
	case "SELECT pg_advisory_lock_shared($1, $2)":
		return len(event.Args) == 2 && event.Args[0] == namespace && event.Args[1] == int32(3)
	case fmt.Sprintf("SELECT pg_advisory_xact_lock_shared(%d, 3)", namespace),
		fmt.Sprintf("SELECT pg_advisory_xact_lock_shared(%d, 5)", namespace),
		fmt.Sprintf("SELECT pg_advisory_xact_lock_shared(%d, 1)", namespace):
		return true
	default:
		return false
	}
}

func (*optimisticSQL) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
