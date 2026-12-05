package persistence

import (
	"errors"
	"testing"
)

func TestLegacyMatchingDiscoveryWithoutProvenance(t *testing.T) {
	for _, tc := range []struct {
		name     string
		key      string
		fence    int
		accepted bool
		want     bool
	}{
		{name: "legacy artist", key: "artist-search:0:10:artist", fence: 1, want: true},
		{name: "legacy catalog", key: "artist-release-browse:artist:0:100", fence: 1, want: true},
		{name: "legacy release", key: "release-search:0:10:album", fence: 1, want: true},
		{name: "legacy recording", key: "recording-search:0:10:track", fence: 1, want: true},
		{name: "legacy lookup stays current", key: "release-lookup:id", fence: 1},
		{name: "owned artist", key: "artist-search:0:10:artist", fence: 2, accepted: true},
		{name: "current fence", key: "artist-search:0:10:artist", fence: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := legacyMatchingDiscoveryWithoutProvenance(tc.accepted, tc.fence, tc.key); got != tc.want {
				t.Fatalf("legacy discovery = %t, want %t", got, tc.want)
			}
		})
	}
	if !errors.Is(ErrMatchingDiscoveryProvenanceMissing, ErrIncomingMatchConflict) ||
		errors.Is(ErrIncomingMatchConflict, ErrMatchingDiscoveryProvenanceMissing) {
		t.Fatal("missing discovery provenance must remain a distinguishable conflict")
	}
}
