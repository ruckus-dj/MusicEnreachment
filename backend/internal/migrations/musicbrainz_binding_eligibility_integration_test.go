//go:build integration

package migrations_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzBindingEligibilityMigrationPopulated(t *testing.T) {
	for _, overlap := range []bool{false, true} {
		name := "preserves owner and unregistered alias"
		if overlap {
			name = "rejects retired owner atomically"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.Open(t)
			ctx := t.Context()
			applyMigrationsThrough(t, db, publicationReconciliationRequiresCurrentMigration)

			provider, source, old, target := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			entity, local := uuid.New(), uuid.New()
			key := target
			if overlap {
				key = old
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
			exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
				VALUES (?,?,'test','https://example.test','config')`, source, provider)
			exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'owner')`, entity, provider, key.String())
			exec(`INSERT INTO local_artist(id) VALUES (?)`, local)
			exec(`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method)
				VALUES (?,?,?,'manual')`, provider, entity, local)
			exec(`INSERT INTO musicbrainz_accepted_alias
				(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
				VALUES (?,'artist',?,?,?,?,'config',1)`, provider, old, target, target, source)

			assertRetained := func() {
				t.Helper()
				var owner, alias bool
				if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_local_artist
					WHERE provider_id=? AND provider_artist_id=? AND local_artist_id=? AND method='manual')`,
					provider, entity, local).Scan(ctx, &owner); err != nil || !owner {
					t.Fatalf("original binding retained = %v, %v", owner, err)
				}
				if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM musicbrainz_accepted_alias
					WHERE provider_id=? AND entity_kind='artist' AND old_mbid=? AND target_mbid=?
					AND issue_target_mbid=? AND provider_source_id=? AND configuration_identity='config' AND issue_fetch_order=1)`,
					provider, old, target, target, source).Scan(ctx, &alias); err != nil || !alias {
					t.Fatalf("original alias retained = %v, %v", alias, err)
				}
			}

			err := migrations.Apply(ctx, db)
			if overlap {
				if err == nil {
					t.Fatal("migration accepted a binding for the retired identity")
				}
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23503" || pgErr.ConstraintName != "musicbrainz_artist_binding_eligible_fk" {
					t.Fatalf("migration error = %v; want artist eligibility foreign key violation", err)
				}
				assertRetained()
				var history int
				if err := db.NewRaw(`SELECT count(*) FROM bun_migrations WHERE name=?`, musicBrainzBindingEligibilityMigration).Scan(ctx, &history); err != nil || history != 0 {
					t.Fatalf("failed migration history = %d, %v", history, err)
				}
				if columnExists(t, db, "provider_local_artist", "binding_provider_key") || columnExists(t, db, "musicbrainz_accepted_alias", "old_provider_key") {
					t.Fatal("failed migration left columns behind")
				}
				var tableExists bool
				if err := db.NewRaw(`SELECT to_regclass('public.musicbrainz_binding_eligibility') IS NOT NULL`).Scan(ctx, &tableExists); err != nil || tableExists {
					t.Fatalf("failed migration left eligibility table = %v, %v", tableExists, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("upgrade populated database: %v", err)
			}
			assertRetained()
			var oldRegistered bool
			if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_artist WHERE provider_id=? AND provider_key=?)`, provider, old.String()).Scan(ctx, &oldRegistered); err != nil || oldRegistered {
				t.Fatalf("alias source registered = %v, %v; want unregistered", oldRegistered, err)
			}
			var ownerKey string
			if err := db.NewRaw(`SELECT binding_provider_key FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, provider, entity).Scan(ctx, &ownerKey); err != nil || ownerKey != target.String() {
				t.Fatalf("backfilled owner key = %q, %v; want %q", ownerKey, err, target)
			}
			for _, identity := range []struct {
				key      uuid.UUID
				bindable bool
			}{{old, false}, {target, true}} {
				var bindable bool
				if err := db.NewRaw(`SELECT bindable FROM musicbrainz_binding_eligibility WHERE provider_id=? AND entity_kind='artist' AND provider_key=?`,
					provider, identity.key.String()).Scan(ctx, &bindable); err != nil || bindable != identity.bindable {
					t.Fatalf("identity %s bindable = %v, %v; want %v", identity.key, bindable, err, identity.bindable)
				}
			}
			group, err := migrations.RollbackLastGroup(ctx, db)
			if err != nil {
				t.Fatalf("rollback eligibility: %v", err)
			}
			assertMigrationGroup(t, group, []string{musicBrainzBindingEligibilityMigration, trackEditionRevisionMigration, catalogEdgeRevisionMigration, providerLayoutRevisionMigration, musicBrainzGraphRevisionMigration, musicBrainzEvidenceRevisionMigration, lookupOutcomeMigration, providerDeliveryResultMigration, operationDiagnosticRevisionMigration, matchingWakeGenerationMigration, matchingDeliveryClaimMigration}, "rolled back")
			assertRetained()
			if columnExists(t, db, "provider_local_artist", "binding_provider_key") {
				t.Fatal("binding witness remains after rollback")
			}
		})
	}
}
