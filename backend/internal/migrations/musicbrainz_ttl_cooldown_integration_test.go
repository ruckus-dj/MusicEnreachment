//go:build integration

package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestBaselineRollbackRefusesMusicBrainzCooldown(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	// PostgreSQL must retain the longest server deadline across independent
	// writers and refuse rollback even without per-key cooldowns.
	server := [32]byte{1}
	until := time.Now().UTC().Truncate(time.Second).Add(120 * time.Second)
	for _, at := range []time.Time{until, until.Add(-time.Minute)} {
		if err := persistence.NewProviderCacheRepository(db).ExtendMusicBrainzServerCooldown(ctx, server, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded server cooldown")
	}
	if saved, err := persistence.NewProviderCacheRepository(db).MusicBrainzServerCooldown(ctx, server); err != nil || !saved.Equal(until) {
		t.Fatalf("server deadline = %v, %v", saved, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_musicbrainz_server_cooldown WHERE server_sha256=?`, server[:]); err != nil {
		t.Fatal(err)
	}
	source := uuid.New()
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO provider_musicbrainz_ttl_cooldown
			(provider_source_id,configuration_identity,operation_kind,provider_cache_key,cooldown_until)
			VALUES (?,'config','provider_release_lookup','release-lookup:test',now()+interval '1 hour')`, source)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded cooldown authority")
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_ttl_cooldown WHERE provider_source_id=?`, source).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("retained cooldown rows = %d, %v", count, err)
	}
}
