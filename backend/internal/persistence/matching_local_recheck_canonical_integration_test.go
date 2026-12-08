//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestLocalRecheckRejectsStaleCanonicalDependenciesPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	cache := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "local-recheck", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	id := "10000000-0000-4000-8000-000000000001"
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,'artist',?,'Artist','{"name":"Artist"}','{"name":{"authority":3,"fetch_order":1}}',3,1,2,now())`, source.ID, provider.ID, id); err != nil {
		t.Fatal(err)
	}
	deps := &MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope:         MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: "config"},
		Entities:      []MatchingCanonicalEntityRef{{Kind: "artist", MBID: id, ContentRevision: 1}},
		Discographies: []MatchingCanonicalDiscographyRef{},
	}
	stage := MatchingProviderLayoutEvidence{ProviderSourceID: source.ID, ConfigurationIdentity: "config", CanonicalDependencies: deps}
	err := db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		return lockMatchingLocalRecheckEvidence(ctx, tx, []MatchingProviderLayoutEvidence{stage})
	})
	if !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("stale canonical dependency: got %v, want conflict", err)
	}
}
