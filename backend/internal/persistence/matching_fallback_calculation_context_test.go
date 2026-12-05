package persistence

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestFallbackCalculationContextCanonicalFieldsOmittedForLegacy(t *testing.T) {
	raw, err := json.Marshal(MatchingFallbackCalculationContext{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("CanonicalUniverse")) || bytes.Contains(raw, []byte("CanonicalData")) {
		t.Fatalf("legacy context contains canonical fields: %s", raw)
	}
	context := MatchingFallbackCalculationContext{CanonicalUniverse: &MatchingFallbackUniverse{Version: MatchingFallbackUniverseVersion}}
	raw, err = json.Marshal(context)
	if err != nil {
		t.Fatal(err)
	}
	var decoded MatchingFallbackCalculationContext
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.CanonicalUniverse == nil || decoded.CanonicalUniverse.Version != MatchingFallbackUniverseVersion {
		t.Fatalf("canonical universe did not round-trip: %s, %v", raw, err)
	}
}
