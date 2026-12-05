package persistence

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestFallbackLookupCanonicalMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  json.RawMessage
		want bool
		err  bool
	}{
		{"legacy", nil, false, false},
		{"canonical", json.RawMessage(`"canonical_fallback_v1"`), true, false},
		{"null", json.RawMessage(`null`), false, true},
		{"unknown", json.RawMessage(`"future"`), false, true},
		{"invalid type", json.RawMessage(`1`), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fallbackLookupCanonicalMode(tc.raw)
			if got != tc.want || (err != nil) != tc.err {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func TestValidFallbackLookupCanonicalSnapshot(t *testing.T) {
	source := uuid.New()
	release := "ec8ff469-9e40-4f23-a98a-377a51386d17"
	snapshot := func() ProviderMatchingSnapshot {
		return ProviderMatchingSnapshot{
			Releases: []MatchingRelease{{ProviderKey: release}},
			CanonicalDependencies: &MatchingCanonicalDependencies{
				SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
				Scope:         MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "identity"},
				Entities:      []MatchingCanonicalEntityRef{{Kind: "release", MBID: release, ContentRevision: 1}},
				Discographies: []MatchingCanonicalDiscographyRef{},
			},
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*ProviderMatchingSnapshot)
		want   bool
	}{
		{"valid", func(*ProviderMatchingSnapshot) {}, true},
		{"missing dependencies", func(s *ProviderMatchingSnapshot) { s.CanonicalDependencies = nil }, false},
		{"missing release ref", func(s *ProviderMatchingSnapshot) { s.CanonicalDependencies.Entities = []MatchingCanonicalEntityRef{} }, false},
		{"unversioned release", func(s *ProviderMatchingSnapshot) { s.CanonicalDependencies.Entities[0].ContentRevision = 0 }, false},
		{"absent release", func(s *ProviderMatchingSnapshot) { s.CanonicalDependencies.Entities[0].Absent = true }, false},
		{"wrong source", func(s *ProviderMatchingSnapshot) { s.CanonicalDependencies.Scope.ProviderSourceID = uuid.New() }, false},
		{"wrong graph", func(s *ProviderMatchingSnapshot) { s.Releases[0].ProviderKey = uuid.NewString() }, false},
		{"extra release ref", func(s *ProviderMatchingSnapshot) {
			s.CanonicalDependencies.Entities = append(s.CanonicalDependencies.Entities, MatchingCanonicalEntityRef{Kind: "release", MBID: "ffffffff-ffff-4fff-8fff-ffffffffffff", ContentRevision: 1})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := snapshot()
			tc.change(&s)
			if got := validFallbackLookupCanonicalSnapshot(s, source, "identity", release); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
