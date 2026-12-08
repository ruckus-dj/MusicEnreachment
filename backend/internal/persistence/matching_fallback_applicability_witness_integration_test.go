//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCanonicalFallbackWitnessRevisionDrift(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	provider, source := uuid.New(), uuid.New()
	const identity = "fallback-witness"
	if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES(?,'musicbrainz')`, provider); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES(?,?,'witness','https://musicbrainz.example/ws/2',?)`, source, provider, identity); err != nil {
		t.Fatal(err)
	}
	if err := NewSettingsRepository(db).Set(ctx, "musicbrainz_config_identity", identity); err != nil {
		t.Fatal(err)
	}
	loser, selected, recording := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, row := range []struct{ kind, id string }{{"release", loser}, {"release", selected}, {"recording", recording}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,?,?,?,'{}',1,1,1,now())`, source, provider, row.kind, row.id, "name"); err != nil {
			t.Fatal(err)
		}
	}
	scope := MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: identity}
	headers, err := MergeMatchingCanonicalDependencies(
		MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope, Entities: []MatchingCanonicalEntityRef{{Kind: "release", MBID: loser, ContentRevision: 1}}, Discographies: []MatchingCanonicalDiscographyRef{}},
		MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope, Entities: []MatchingCanonicalEntityRef{{Kind: "release", MBID: selected, ContentRevision: 1}}, Discographies: []MatchingCanonicalDiscographyRef{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	projection := MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope, Entities: []MatchingCanonicalEntityRef{{Kind: "recording", MBID: recording, ContentRevision: 1}}, Discographies: []MatchingCanonicalDiscographyRef{}}
	sets := []MatchingCanonicalDependencies{headers, projection}
	request := uuid.New()
	projectionJSON, err := json.Marshal(ProviderMatchingSnapshot{CanonicalDependencies: &projection})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := MatchingFallbackCalculationContext{
		RunSourceID: source, RunConfiguration: identity,
		CanonicalUniverse: &MatchingFallbackUniverse{}, CanonicalData: &MatchingCanonicalData{Dependencies: headers},
		AcceptedShortlist: MatchingAcceptedShortlist{RankedReleaseIDs: []string{selected}},
		Lookups:           []MatchingFallbackCalculationLookupAuthority{{RequestID: request, ReleaseID: selected}},
		LookupReceipts:    []MatchingFallbackLookupReceipt{{RequestID: request, AcceptedProjection: projectionJSON}},
	}
	validate := func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validateCanonicalFallbackCalculationWitnessesTx(ctx, tx, snapshot)
		})
	}
	if err := validate(); err != nil {
		t.Fatalf("unchanged witnesses: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=2 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source, loser); err != nil {
		t.Fatal(err)
	}
	if err := validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("losing header drift: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=1 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source, loser); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=2 WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, source, recording); err != nil {
		t.Fatal(err)
	}
	if err := validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("projection drift: %v", err)
	}
	snapshot.LookupReceipts[0].AcceptedProjection = json.RawMessage(`{}`)
	if err := validate(); err == nil || errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("missing projection witness must not be classified as drift: %v", err)
	}
	sets[1].Scope.ConfigurationIdentity = "corrupt"
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return validateCanonicalFallbackWitnessSetsTx(ctx, tx, scope, sets)
	})
	if err == nil || errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("corrupt witness must not be classified as drift: %v", err)
	}
}
