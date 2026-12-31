package persistence

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

type localProviderGuardKey struct{}

// One observation per outer Save/Read transaction. Only the single Local
// provider row has a known identity across unrelated catalog selections.
type localProviderGuard struct {
	begin, end, validated int64
	locked, conflict, row bool
}

var localProviderOrigin = time.Now()

func localProviderTime() int64 { return time.Since(localProviderOrigin).Nanoseconds() }

func (g *localProviderGuard) record(result sql.Result, err error) {
	g.end = localProviderTime()
	if err == nil {
		n, countErr := result.RowsAffected()
		g.locked = countErr == nil && n == 1
		return
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "55P03" {
		g.conflict = true
		// Relation timeouts share the SQLSTATE. Unknown server messages
		// (including translations) cannot certify a row conflict.
		g.row = strings.HasPrefix(pg.Message, "could not obtain lock on row in relation ")
	}
}

func (g *localProviderGuard) validate(ctx context.Context, tx bun.Tx, result LocalCatalogResult) error {
	ctx = context.WithValue(ctx, localProviderGuardKey{}, g)
	err := ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, result.HeaderDigest, result.ReleaseIDs, result.LayoutDigest)
	if err == nil {
		// Stop before secondary work can roll back to an earlier savepoint.
		g.validated = localProviderTime()
	}
	return err
}

// Only the outer transaction's success certifies the interval. Never use
// callback exit or the end of Commit as a lock release timestamp.
func (g *localProviderGuard) log(ctx context.Context, path string, err error) {
	var attrs []slog.Attr
	switch {
	case g.conflict:
		attrs = []slog.Attr{slog.String("sqlstate", "55P03"), slog.Bool("row_conflict", g.row),
			slog.Int64("begin_sql_ns", g.begin), slog.Int64("end_sql_ns", g.end)}
	case g.locked && err == nil && g.validated > g.end:
		attrs = []slog.Attr{slog.String("commit", "confirmed"),
			slog.Int64("acquired_ns", g.end), slog.Int64("validated_ns", g.validated)}
	default:
		return
	}
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok {
		attrs = append(attrs, slog.String("diagnostic_ref", stamp.Reference()), slog.Int("river_attempt", stamp.Attempt))
	}
	logger, _ := ctx.Value(publishedLoggerKey{}).(*slog.Logger)
	if logger == nil {
		logger = slog.Default()
	}
	logger.LogAttrs(ctx, slog.LevelInfo, "local provider guard", append(attrs,
		slog.String("path", path), slog.String("lock_target", "local provider"))...)
}
