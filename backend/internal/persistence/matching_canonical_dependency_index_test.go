package persistence

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

func TestCanonicalDependenciesJSON(t *testing.T) {
	if got := canonicalDependenciesJSON(nil); got != nil {
		t.Fatalf("nil dependencies encoded as %v", got)
	}
	deps := &MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope: MatchingCanonicalScope{
			ProviderSourceID:      uuid.New(),
			ConfigurationIdentity: "config",
		},
		Entities:      []MatchingCanonicalEntityRef{{Kind: "artist", MBID: uuid.NewString(), ContentRevision: 7}},
		Discographies: []MatchingCanonicalDiscographyRef{},
	}
	var decoded MatchingCanonicalDependencies
	if err := json.Unmarshal([]byte(canonicalDependenciesJSON(deps).(string)), &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*deps, decoded) {
		t.Fatalf("round trip: got %+v, want %+v", decoded, *deps)
	}
}
