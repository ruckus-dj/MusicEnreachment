package persistence

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestMatchingLayoutProviderM021LookupKeys(t *testing.T) {
	release := uuid.NewString()
	evidence := MatchingProviderLayoutEvidence{
		SchemaVersion: MatchingProviderLayoutEvidenceVersion, ProviderSourceID: uuid.New(), ProviderID: uuid.New(),
		Namespace: "musicbrainz", Endpoint: "https://example.test", ConfigurationIdentity: "config",
		ReleaseKeys: []string{release}, QueryKeys: []string{"release-search:query"},
		PageKeys: []string{"artist-release-browse:page"}, HydrationKeys: []string{"release-lookup:" + release},
		AcceptedProjectionRevision: strings.Repeat("a", 64),
	}
	keys, err := validateMatchingProviderLayoutEvidence(evidence)
	if err != nil || !reflect.DeepEqual(keys, evidence.HydrationKeys) {
		t.Fatalf("lookup keys = %v, %v", keys, err)
	}
	evidence.HydrationKeys = []string{"release-lookup:" + release, "release-lookup:" + uuid.NewString()}
	if _, err := validateMatchingProviderLayoutEvidence(evidence); err == nil {
		t.Fatal("extra lookup accepted")
	}
	evidence.HydrationKeys = nil
	evidence.QueryKeys = []string{"release-lookup:" + release}
	if _, err := validateMatchingProviderLayoutEvidence(evidence); err == nil {
		t.Fatal("discovery key accepted as lookup")
	}
	evidence.ReleaseKeys = nil
	evidence.QueryKeys = []string{"release-search:negative"}
	if keys, err := validateMatchingProviderLayoutEvidence(evidence); err != nil || len(keys) != 0 {
		t.Fatalf("empty discovery result = %v, %v", keys, err)
	}
	evidence.PageKeys = nil
	evidence.QueryKeys = []string{"recording-search:0:10:track", "release-search:0:10:album"}
	for i := 1; i <= 105; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		evidence.ReleaseKeys = append(evidence.ReleaseKeys, id)
		evidence.HydrationKeys = append(evidence.HydrationKeys, "release-lookup:"+id)
	}
	if keys, err := validateMatchingProviderLayoutEvidence(evidence); err != nil || !reflect.DeepEqual(keys, evidence.HydrationKeys) {
		t.Fatalf("complete Local release universe rejected: %d lookup keys, %v", len(keys), err)
	}
	evidence.HydrationKeys = evidence.HydrationKeys[:len(evidence.HydrationKeys)-1]
	if _, err := validateMatchingProviderLayoutEvidence(evidence); err == nil {
		t.Fatal("Local release universe accepted without the last lookup")
	}
}

func TestMatchingLayoutProviderM021RevisionIgnoresDiscovery(t *testing.T) {
	key := "release-lookup:" + uuid.NewString()
	snapshot := ProviderMatchingSnapshot{Responses: map[string]*ProviderCachedResponse{
		key: {Payload: []byte(`{"id":"release"}`)},
	}}
	revision := func() string {
		t.Helper()
		result, err := MatchingLocalRecheckProviderRevision(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	initial := revision()
	snapshot.Responses["release-search:query"] = &ProviderCachedResponse{Payload: []byte(`{"releases":[]}`)}
	snapshot.Responses["artist-release-browse:page"] = &ProviderCachedResponse{Payload: []byte(`{"releases":[]}`)}
	if got := revision(); got != initial {
		t.Fatal("discovery changed lookup revision")
	}
	snapshot.Responses[key].Payload = []byte(`{"id":"changed"}`)
	if got := revision(); got == initial {
		t.Fatal("lookup payload did not change revision")
	}
}
