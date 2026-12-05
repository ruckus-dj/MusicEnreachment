package persistence

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestDecodeCanonicalArtistApplyIntent(t *testing.T) {
	intent := matchingApplyIntent{SchemaVersion: 1, Authority: canonicalArtistApplyAuthority,
		ParentRunID: uuid.New(), GroupID: uuid.New(), EvaluationRevision: "revision", ExecutionEpoch: 1}
	for _, test := range []struct {
		name string
		edit func(*matchingApplyIntent)
		want bool
	}{
		{"current", func(*matchingApplyIntent) {}, true},
		{"unmarked", func(i *matchingApplyIntent) { i.Authority = "" }, false},
		{"wrong authority", func(i *matchingApplyIntent) { i.Authority = "other" }, false},
		{"missing epoch", func(i *matchingApplyIntent) { i.ExecutionEpoch = 0 }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := intent
			test.edit(&value)
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			_, err = decodeCanonicalArtistApplyIntent(raw)
			if (err == nil) != test.want {
				t.Fatalf("decode: %v, want success=%v", err, test.want)
			}
		})
	}
}

func TestFrozenMatchingCanonicalWitnessMatches(t *testing.T) {
	deps := &MatchingCanonicalDependencies{SchemaVersion: 1, Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}}
	copyDeps := *deps
	changed := *deps
	changed.Entities = []MatchingCanonicalEntityRef{{Kind: "artist", MBID: "different", ContentRevision: 1}}
	for _, test := range []struct {
		name   string
		header *MatchingCanonicalDependencies
		seal   *MatchingCanonicalDependencies
		want   bool
	}{
		{"legacy", nil, nil, true},
		{"matching", deps, &copyDeps, true},
		{"missing header", nil, deps, false},
		{"missing seal", deps, nil, false},
		{"different", &changed, deps, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := frozenMatchingCanonicalWitnessMatches(test.header, MatchingFallbackSealAuthority{CanonicalDependencies: test.seal}); got != test.want {
				t.Fatalf("witness match = %v, want %v", got, test.want)
			}
		})
	}
}

func TestSupportedFrozenApplyAuthority(t *testing.T) {
	deps := &MatchingCanonicalDependencies{}
	for _, test := range []struct {
		name        string
		disposition string
		deps        *MatchingCanonicalDependencies
		sealDigest  string
		wantDigest  string
		want        bool
	}{
		{"current canonical", "qualified", deps, "digest", "digest", true},
		{"unmarked query", "qualified", nil, "digest", "digest", false},
		{"no query is not an apply", "no_query", nil, "digest", "digest", false},
		{"mismatched digest", "qualified", deps, "digest", "other", false},
		{"missing digest", "qualified", deps, "", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			seal := MatchingFallbackSealAuthority{Disposition: test.disposition, CanonicalDependencies: test.deps, Digest: test.sealDigest}
			if got := supportedFrozenApplyAuthority(seal, test.wantDigest); got != test.want {
				t.Fatalf("supported=%v, want %v", got, test.want)
			}
		})
	}
}
