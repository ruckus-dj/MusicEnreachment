package persistence

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCanonicalAcquisitionSealDependencies(t *testing.T) {
	release := "00000000-0000-4000-8000-000000000001"
	key := "release-lookup:" + release
	deps := MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope: MatchingCanonicalScope{
			ProviderSourceID: uuid.New(), ConfigurationIdentity: "config",
		},
		Entities:      []MatchingCanonicalEntityRef{{Kind: "release", MBID: release, ContentRevision: 1}},
		Discographies: []MatchingCanonicalDiscographyRef{},
	}
	input := MatchingAcquisitionEvaluationInput{
		SchemaVersion: 2, GroupIDs: []uuid.UUID{uuid.New()}, ReleaseIDs: []string{release},
		CatalogCacheKeys: []string{"catalog"}, ReleaseLookupCacheKeys: []string{key},
		ReleaseLookupPayloadSHA256: map[string]string{key: strings.Repeat("a", 64)},
		CanonicalDependencies:      &deps,
	}
	_, encoded, original, err := canonicalMatchingAcquisitionInput(input)
	if err != nil || !strings.Contains(string(encoded), `"canonical_dependencies"`) {
		t.Fatalf("canonical dependencies were not encoded: %s (%v)", encoded, err)
	}
	deps.Entities[0].ContentRevision++
	_, _, changed, err := canonicalMatchingAcquisitionInput(input)
	if err != nil || original == changed {
		t.Fatalf("dependency revision did not change digest: %v", err)
	}
	deps.Entities = nil
	if _, _, _, err := canonicalMatchingAcquisitionInput(input); err == nil {
		t.Fatal("missing canonical entity observation was accepted")
	}
}
