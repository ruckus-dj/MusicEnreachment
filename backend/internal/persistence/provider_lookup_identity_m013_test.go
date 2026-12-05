package persistence

import (
	"encoding/json"
	"testing"
)

func TestProviderLookupObjectIdentityM013(t *testing.T) {
	const id = "550e8400-e29b-41d4-a716-446655440000"
	for _, test := range []struct {
		name string
		raw  string
		want bool
	}{
		{"omitted", "", true},
		{"sparse", `{"title":"release"}`, true},
		{"matching", `{"id":"550E8400-E29B-41D4-A716-446655440000"}`, true},
		{"different", `{"id":"550e8400-e29b-41d4-a716-446655440001"}`, false},
		{"non-string", `{"id":42}`, false},
		{"not-object", `[]`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := providerLookupObjectIdentity(json.RawMessage(test.raw), id); got != test.want {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}
