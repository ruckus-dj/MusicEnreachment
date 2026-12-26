package local

import (
	"encoding/json"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestLocalShortlistKeepsEditionAlternative(t *testing.T) {
	headers := []catalogdb.MatchingLocalSelectionHeader{
		{ProviderKey: "00000000-0000-4000-8000-000000000001", Title: "Album"},
		{ProviderKey: "00000000-0000-4000-8000-000000000002", Title: "Album", Disambiguation: "Remaster"},
	}
	members := []domain.CatalogMember{{MemberID: domain.MediaVariantID{1}, Tags: json.RawMessage(`{"ALBUM":["Album Remaster"]}`)}}
	got, err := rankLocalHeaders(members, headers)
	if err != nil || len(got) != 2 || got[0] != headers[1].ProviderKey {
		t.Fatalf("Local ranking %v, %v", got, err)
	}
}
