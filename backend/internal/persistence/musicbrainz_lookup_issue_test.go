package persistence

import "testing"

func TestMusicBrainzDirectLookupKey(t *testing.T) {
	const id = "b10bbbfc-cf9e-42e0-be17-e2c3e1d2600d"
	for _, tc := range []struct {
		key, kind string
		valid     bool
	}{
		{"artist-lookup:" + id, "artist", true},
		{"release-lookup:" + id, "release", true},
		{"recording-lookup:" + id, "recording", true},
		{"artist-search:" + id, "", false},
		{"artist-lookup:B10BBBFC-CF9E-42E0-BE17-E2C3E1D2600D", "artist", false},
		{"artist-lookup:00000000-0000-0000-0000-000000000000", "artist", false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			kind, _, ok := musicBrainzDirectLookupKey(tc.key)
			if kind != tc.kind || ok != tc.valid {
				t.Fatalf("got %q, %v; want %q, %v", kind, ok, tc.kind, tc.valid)
			}
		})
	}
}
