package persistence

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"
)

// Serialize even the first deadline, when there is no row to lock yet.
func lockMusicBrainzServer(ctx context.Context, tx bun.Tx, server [32]byte) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('mb-server'),hashtext(encode(?::bytea,'hex')))`, server[:])
	return err
}

// The server's deadline is independent of catalog identity and cache keys.
func (repository *ProviderCacheRepository) MusicBrainzServerCooldown(ctx context.Context, server [32]byte) (time.Time, error) {
	var until time.Time
	err := repository.db.NewRaw(`SELECT retry_after FROM provider_musicbrainz_server_cooldown
		WHERE server_sha256=?`, server[:]).Scan(ctx, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, deliveryJournalError{err}
	}
	return until, nil
}

func (repository *ProviderCacheRepository) ExtendMusicBrainzServerCooldown(ctx context.Context, server [32]byte, until time.Time) error {
	// PostgreSQL stores microseconds. Never round a deadline down.
	if until.Nanosecond()%1000 != 0 {
		until = until.Truncate(time.Microsecond).Add(time.Microsecond)
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockMusicBrainzServer(ctx, tx, server); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO provider_musicbrainz_server_cooldown AS c
		(server_sha256,retry_after) VALUES (?,?)
		ON CONFLICT (server_sha256) DO UPDATE SET retry_after=GREATEST(c.retry_after,excluded.retry_after)`,
			server[:], until)
		return err
	})
}
