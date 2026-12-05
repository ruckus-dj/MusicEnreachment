package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCanonicalFallbackCalculationShortlist(t *testing.T) {
	var hits []string
	for i := 1; i <= 12; i++ {
		hits = append(hits, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d"}`, i))
	}
	payload := json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-000000000100","releases":[%s]}]}`, strings.Join(hits, ",")))
	encoded, err := canonicalMatchingJSON(payload)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(encoded)
	receipt := MatchingFallbackSearchReceipt{RequestID: uuid.New(), Payload: payload, PayloadDigestVersion: 2, PayloadSHA256: hex.EncodeToString(digest[:])}
	universe, err := MatchingFallbackUniverseFromReceipt("provider_recording_search", receipt)
	if err != nil {
		t.Fatal(err)
	}
	source := uuid.New()
	data := MatchingCanonicalData{Dependencies: MatchingCanonicalDependencies{
		SchemaVersion: 1, Scope: MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "config"},
		Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{},
	}}
	var lookups []MatchingFallbackCalculationLookupAuthority
	output := MatchingFallbackCanonicalStageOutput{CanonicalMode: MatchingCanonicalFallbackMode, SearchRequestID: receipt.RequestID}
	for _, id := range universe.ReleaseIDs {
		ref := MatchingCanonicalEntityRef{Kind: "release", MBID: id, ContentRevision: 1}
		data.Dependencies.Entities = append(data.Dependencies.Entities, ref)
		data.Entities = append(data.Entities, MatchingCanonicalEntity{Ref: ref})
		lookup := MatchingFallbackCalculationLookupAuthority{ReleaseID: id, RequestID: uuid.New(), CacheKey: "release-lookup:" + id}
		lookups = append(lookups, lookup)
		output.Lookups = append(output.Lookups, MatchingFallbackCanonicalLookup{ReleaseID: id, RequestID: lookup.RequestID, CacheKey: lookup.CacheKey})
	}
	input, _ := json.Marshal(map[string]any{"release_ids": universe.ReleaseIDs, "search_manifest": universe})
	out, _ := json.Marshal(output)
	snapshot := MatchingFallbackCalculationContext{RunSourceID: source, RunConfiguration: "config", SearchKind: universe.Kind,
		SearchReceipt: receipt, CanonicalUniverse: &universe, CanonicalData: &data, PhaseInput: input, PhaseOutput: out, Lookups: lookups}
	ranked := append([]string{}, universe.ReleaseIDs[:10]...)
	if _, err := canonicalFallbackCalculationShortlist(snapshot, ranked); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		rank []string
	}{
		{"too few", ranked[:9]},
		{"too many", universe.ReleaseIDs},
		{"duplicate", append(append([]string{}, ranked[:9]...), ranked[0])},
		{"outside", append(append([]string{}, ranked[:9]...), uuid.NewString())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := canonicalFallbackCalculationShortlist(snapshot, tc.rank); err == nil {
				t.Fatal("invalid ranking accepted")
			}
		})
	}
	data.Entities[0].Ref.ContentRevision++
	if _, err := canonicalFallbackCalculationShortlist(snapshot, ranked); err == nil {
		t.Fatal("changed canonical dependency accepted")
	}
}
