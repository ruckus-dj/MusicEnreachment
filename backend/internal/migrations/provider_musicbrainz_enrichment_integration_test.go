//go:build integration

package migrations_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
)

func TestMusicBrainzEnrichmentRetiresAlbumDiscographyOwner(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	up, err := os.ReadFile("20261205120000_provider_catalog_enrichment_cursor.tx.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("20261205120000_provider_catalog_enrichment_cursor.tx.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	run := func(script []byte) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, string(script))
			return err
		})
	}
	if columnExists(t, db, "publication_automatic_album", "discography_owner") {
		t.Fatal("current schema retained the discography owner")
	}
	if err := run(down); err != nil {
		t.Fatalf("restore historical schema: %v", err)
	}
	ownerID, artworkID, owner := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO publication_automatic_album
			(apply_operation_id,output_epoch,release_id,scope,album_delivery,discography_owner,artwork_job_id)
			VALUES (?,?,?,'[{}]',?,?,NULL),(?,?,?,'[{}]',?,NULL,42)`,
			ownerID, uuid.New(), uuid.New(), uuid.New(), owner,
			artworkID, uuid.New(), uuid.New(), uuid.New())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := run(up); err == nil || !strings.Contains(err.Error(), "finish pending automatic album discography") {
		t.Fatalf("upgrade with a discography owner = %v; want refusal", err)
	}
	var retained uuid.UUID
	if err := db.NewRaw(`SELECT discography_owner FROM publication_automatic_album WHERE apply_operation_id=?`, ownerID).Scan(ctx, &retained); err != nil || retained != owner {
		t.Fatalf("failed upgrade changed owner: %s, %v", retained, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publication_automatic_album SET discography_owner=NULL WHERE apply_operation_id=?`, ownerID); err != nil {
		t.Fatal(err)
	}
	if err := run(up); err != nil {
		t.Fatalf("upgrade without discography owners: %v", err)
	}
	if columnExists(t, db, "publication_automatic_album", "discography_owner") {
		t.Fatal("upgrade retained the discography owner")
	}
	var artworkJobID int64
	if err := db.NewRaw(`SELECT artwork_job_id FROM publication_automatic_album WHERE apply_operation_id=?`, artworkID).Scan(ctx, &artworkJobID); err != nil || artworkJobID != 42 {
		t.Fatalf("upgrade changed artwork handoff: %d, %v", artworkJobID, err)
	}
	if err := run(down); err != nil {
		t.Fatalf("restore historical schema after upgrade: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publication_automatic_album SET discography_owner=? WHERE apply_operation_id=?`, owner, artworkID); err == nil {
		t.Fatal("restored schema accepted simultaneous artwork and discography owners")
	}
}

func TestMusicBrainzEnrichmentRetiresLegacyDiscographyOwnerKinds(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	up, err := os.ReadFile("20261205120000_provider_catalog_enrichment_cursor.tx.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("20261205120000_provider_catalog_enrichment_cursor.tx.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	run := func(script []byte) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, string(script))
			return err
		})
	}
	if err := run(down); err != nil {
		t.Fatalf("restore historical schema: %v", err)
	}
	repo := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	insertCheckpoint := func(kind string, owner uuid.UUID) error {
		_, err := db.ExecContext(ctx, `INSERT INTO artist_discography_checkpoint
			(owner_kind,owner_id,provider_source_id,configuration_identity,artist_mbid,release_total,next_offset,release_keys,release_hints)
			VALUES (?,?,?,'config',?,0,0,'[]','[]')`, kind, owner, source.ID, uuid.New())
		return err
	}
	insertLease := func(kind string, owner uuid.UUID) error {
		_, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography_lease
			(provider_source_id,configuration_identity,artist_mbid,token,owner_kind,owner_id,expires_at)
			VALUES (?,'config',?,?,?,?,now())`, source.ID, uuid.New(), uuid.New(), kind, owner)
		return err
	}
	for _, kind := range []string{"operation", "inline"} {
		if err := insertCheckpoint(kind, uuid.New()); err != nil {
			t.Fatalf("insert %s checkpoint: %v", kind, err)
		}
		if err := insertLease(kind, uuid.New()); err != nil {
			t.Fatalf("insert %s lease: %v", kind, err)
		}
	}
	for _, test := range []struct {
		name   string
		table  string
		kind   string
		insert func(string, uuid.UUID) error
	}{
		{name: "album checkpoint", table: "artist_discography_checkpoint", kind: "album", insert: insertCheckpoint},
		{name: "album lease", table: "provider_artist_discography_lease", kind: "album", insert: insertLease},
		{name: "unknown lease", table: "provider_artist_discography_lease", kind: "unknown", insert: insertLease},
	} {
		t.Run(test.name, func(t *testing.T) {
			owner := uuid.New()
			if err := test.insert(test.kind, owner); err != nil {
				t.Fatal(err)
			}
			if err := run(up); err == nil || !strings.Contains(err.Error(), "finish incompatible artist discography owners") {
				t.Fatalf("upgrade with incompatible owner = %v; want refusal", err)
			}
			var retained bool
			if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM `+test.table+` WHERE owner_id=?)`, owner).Scan(ctx, &retained); err != nil || !retained {
				t.Fatalf("failed upgrade lost owner: %t, %v", retained, err)
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM `+test.table+` WHERE owner_id=?`, owner); err != nil {
				t.Fatal(err)
			}
		})
	}
	if err := run(up); err != nil {
		t.Fatalf("upgrade with current owners: %v", err)
	}
	for _, table := range []string{"artist_discography_checkpoint", "provider_artist_discography_lease"} {
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM `+table+` WHERE owner_kind IN ('operation','inline')`).Scan(ctx, &count); err != nil || count != 2 {
			t.Fatalf("current owners in %s = %d, %v", table, count, err)
		}
	}
	if err := insertCheckpoint("album", uuid.New()); err == nil {
		t.Fatal("current schema accepted an album checkpoint")
	}
	for _, kind := range []string{"album", "unknown"} {
		if err := insertLease(kind, uuid.New()); err == nil {
			t.Fatalf("current schema accepted a %s lease", kind)
		}
	}
	if err := run(down); err != nil {
		t.Fatalf("restore historical owner kinds: %v", err)
	}
	if err := insertCheckpoint("album", uuid.New()); err != nil {
		t.Fatalf("historical schema rejected album checkpoint: %v", err)
	}
	if err := insertLease("unknown", uuid.New()); err != nil {
		t.Fatalf("historical schema unexpectedly constrained lease owner: %v", err)
	}
}

func TestMusicBrainzEnrichmentRollbackRefusesLiveAuthority(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_config_identity','config')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
		(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision)
		VALUES (?,'config','release',?,1)`, source.ID, uuid.New()); err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("20261205120000_provider_catalog_enrichment_cursor.tx.down.sql")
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
		t.Fatal("rollback discarded a pending intent")
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET settled_at=now();
		INSERT INTO river_job(kind,args) VALUES ('musicbrainz_catalog_entity_v1','{}')`); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err == nil {
		t.Fatal("rollback discarded cursors while a catalog job was live")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE kind='musicbrainz_catalog_entity_v1'`); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err != nil {
		t.Fatalf("rollback with only settled cursors: %v", err)
	}
}

func TestMusicBrainzEnrichmentRollbackDiscardsRetiredPending(t *testing.T) {
	for _, current := range []struct {
		name     string
		identity string
	}{
		{name: "absent"},
		{name: "changed", identity: "new-config"},
	} {
		t.Run(current.name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := t.Context()
			repo := persistence.NewProviderCacheRepository(db)
			provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
			if err := repo.CreateProvider(ctx, &provider); err != nil {
				t.Fatal(err)
			}
			source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "old-config"}
			if err := repo.CreateProviderSource(ctx, &source); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM app_setting WHERE setting_name='musicbrainz_config_identity'`); err != nil {
				t.Fatal(err)
			}
			if current.identity != "" {
				if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, current.identity); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
				(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision)
				VALUES (?,'old-config','release',?,1)`, source.ID, uuid.New()); err != nil {
				t.Fatal(err)
			}
			down, err := os.ReadFile("20261205120000_provider_catalog_enrichment_cursor.tx.down.sql")
			if err != nil {
				t.Fatal(err)
			}
			rollback := func() error {
				return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					_, err := tx.ExecContext(ctx, string(down))
					return err
				})
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO river_job(kind,args) VALUES ('musicbrainz_catalog_entity_v1','{}')`); err != nil {
				t.Fatal(err)
			}
			if err := rollback(); err == nil {
				t.Fatal("rollback discarded a retired cursor while a catalog job was live")
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE kind='musicbrainz_catalog_entity_v1'`); err != nil {
				t.Fatal(err)
			}
			if err := rollback(); err != nil {
				t.Fatalf("rollback with retired pending cursor: %v", err)
			}
		})
	}
}
