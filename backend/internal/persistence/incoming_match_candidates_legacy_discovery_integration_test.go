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

func TestLegacyMatchingDiscoveryFenceClassifiesMissingProvenance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	providerID, sourceID := uuid.New(), uuid.New()
	const identity, endpoint, namespace = "legacy-discovery-config", "https://musicbrainz.example/ws/2", "legacy-discovery"
	if _, err := db.NewRaw(`INSERT INTO provider(id,code) VALUES(?,?)`, providerID, "legacy-"+providerID.String()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES(?,?,?,?,?)`,
		sourceID, providerID, namespace, endpoint, identity).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := NewSettingsRepository(db).Set(ctx, "musicbrainz_config_identity", identity); err != nil {
		t.Fatal(err)
	}
	revision := "saved-revision"
	for _, tc := range []struct {
		name        string
		key         string
		wantMissing bool
	}{
		{name: "legacy unowned search", key: "recording-search:0:10:track", wantMissing: true},
		{name: "lookup freshness conflict", key: "release-lookup:missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evaluation := IncomingMatchEvaluation{TargetFenceVersion: 1, Provider: IncomingMatchProviderFence{
				ProviderID: providerID, ProviderSourceID: sourceID, ConfigurationIdentity: identity,
				Namespace: namespace, Endpoint: endpoint, CacheKey: tc.key, CacheRevision: &revision,
				CacheRevisions: map[string]*string{tc.key: &revision},
			}}
			err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return lockAndValidateMatchProviderTx(ctx, tx, evaluation, false)
			})
			if !errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingDiscoveryProvenanceMissing) != tc.wantMissing {
				t.Fatalf("provider fence error=%v, missing provenance=%t", err, tc.wantMissing)
			}
		})
	}
}
