package persistence

import "testing"

func TestMusicBrainzRecordingLinkMBID(t *testing.T) {
	const id = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name  string
		links []LibraryCatalogProviderLink
		want  string
	}{
		{name: "missing"},
		{name: "unrelated provider", links: []LibraryCatalogProviderLink{{ProviderCode: "other", ProviderKey: id}}},
		{name: "valid", links: []LibraryCatalogProviderLink{{ProviderCode: "musicbrainz", ProviderKey: id}}, want: id},
		{name: "invalid", links: []LibraryCatalogProviderLink{{ProviderCode: "musicbrainz", ProviderKey: "bad"}}},
		{name: "ambiguous", links: []LibraryCatalogProviderLink{{ProviderCode: "musicbrainz", ProviderKey: id}, {ProviderCode: "musicbrainz", ProviderKey: id}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := musicBrainzRecordingLinkMBID(tt.links); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
