//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCanonicalProviderFenceIgnoresWireRevisionButRejectsContentDrift(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	providerID, sourceID := uuid.New(), uuid.New()
	const identity, endpoint, namespace = "canonical-fence", "https://musicbrainz.example/ws/2", "canonical"
	if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES(?,'musicbrainz')`, providerID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES(?,?,?,?,?)`, sourceID, providerID, namespace, endpoint, identity); err != nil {
		t.Fatal(err)
	}
	if err := NewSettingsRepository(db).Set(ctx, "musicbrainz_config_identity", identity); err != nil {
		t.Fatal(err)
	}
	artist := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,'artist',?,'Artist','{}',1,1,1,now())`, sourceID, providerID, artist); err != nil {
		t.Fatal(err)
	}
	key, oldRevision := "release-lookup:unused", "old"
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,revision,generation,fetch_order) VALUES (?,?,?,'{"a":1,"b":2}',now(),'old',1,1)`, sourceID, providerID, key); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_response_cache SET payload='{"b":2,"a":1}',revision='new' WHERE provider_source_id=? AND cache_key=?`, sourceID, key); err != nil {
		t.Fatal(err)
	}
	deps := MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope:         MatchingCanonicalScope{ProviderSourceID: sourceID, ConfigurationIdentity: identity},
		Entities:      []MatchingCanonicalEntityRef{{Kind: "artist", MBID: artist, ContentRevision: 1}},
		Discographies: []MatchingCanonicalDiscographyRef{},
	}
	evaluation := IncomingMatchEvaluation{Provider: IncomingMatchProviderFence{
		ProviderID: providerID, ProviderSourceID: sourceID, ConfigurationIdentity: identity,
		Namespace: namespace, Endpoint: endpoint, CacheKey: key, CacheRevision: &oldRevision,
		CacheRevisions: map[string]*string{key: &oldRevision}, AcceptedProjectionRevision: "old-projection",
	}, Groups: []IncomingMatchGroupEvaluation{{CanonicalDependencies: &deps}}}
	validate := func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return lockAndValidateMatchProviderTx(ctx, tx, evaluation, false)
		})
	}
	if err := validate(); err != nil {
		t.Fatalf("wire-only cache change: %v", err)
	}
	evaluation.Groups[0].CanonicalDependencies = nil
	if err := validate(); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("legacy cache change: %v", err)
	}
	evaluation.Groups[0].CanonicalDependencies = &deps
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=2 WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, sourceID, artist); err != nil {
		t.Fatal(err)
	}
	if err := validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("canonical revision change: %v", err)
	}
}
