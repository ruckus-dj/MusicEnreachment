//go:build integration

package migrations_test

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzTTLCooldownRollbackGuardPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "cooldown-rollback", Endpoint: "https://example.invalid", ConfigurationIdentity: "config"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	key := "release-lookup:" + uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_ttl_cooldown
		(provider_source_id,configuration_identity,operation_kind,provider_cache_key,cooldown_until)
		VALUES (?,'config','provider_release_lookup',?,now()+interval '1 hour')`, source.ID, key); err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("20261205130000_musicbrainz_ttl_cooldown.tx.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	rollback := func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, string(down))
			return err
		})
	}
	if err := rollback(); err == nil {
		t.Fatal("rollback discarded an unexpired cooldown")
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_ttl_cooldown SET cooldown_until=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation
		(id,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,provider_cache_key)
		VALUES (?,'provider_release_lookup','queued','queued','{"ttl_refresh":true}',?,'config',?)`, uuid.New(), source.ID, key); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err == nil {
		t.Fatal("rollback discarded active TTL delivery authority")
	}
	if _, err := db.ExecContext(ctx, `UPDATE operation SET input_snapshot='{"initial_acquisition":true}' WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err == nil {
		t.Fatal("rollback discarded active initial acquisition")
	}
	if _, err := db.ExecContext(ctx, `UPDATE operation SET input_snapshot='{"initial_acquisition":false}' WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err == nil {
		t.Fatal("rollback discarded an intent containing the new field")
	}
	if _, err := db.ExecContext(ctx, `UPDATE operation SET state='failed',finished_at=now(),safe_error='failure' WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO river_job(kind,args)
		SELECT 'provider_fetch_v1',jsonb_build_object('operation_id',id::text) FROM operation WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err == nil {
		t.Fatal("rollback discarded an active new-intent delivery")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE kind='provider_fetch_v1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM operation WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err != nil {
		t.Fatalf("rollback after authority expired: %v", err)
	}
}
