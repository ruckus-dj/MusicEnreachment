package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingFallbackCanonicalShortlist(t *testing.T) {
	const count = MatchingReleaseShortlistLimit + 1
	want := make([]string, 0, count)
	releases := make([]map[string]string, 0, count)
	hydrated := make([]catalogdb.MatchingRelease, 0, count)
	for i := 1; i <= count; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		want = append(want, id)
		releases = append(releases, map[string]string{"id": id, "title": "misleading search title"})
		hydrated = append(hydrated, matchingLayoutIncomingRelease(id, 1, `{}`))
	}
	payload, err := json.Marshal(map[string]any{"count": 2, "offset": 0, "recordings": []any{
		map[string]any{"id": "00000000-0000-4000-8000-000000000100", "releases": releases},
		map[string]any{"id": "00000000-0000-4000-8000-000000000101", "releases": releases[:1]},
	}})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := persistence.FallbackSearchReleaseIDs("provider_recording_search", payload)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(accepted, want) {
		t.Fatalf("accepted release universe = %v, want %v", accepted, want)
	}
	slices.Reverse(hydrated)
	got, err := RankCurrentFallbackReleases(nil, hydrated)
	if err != nil || !slices.Equal(got, accepted) {
		t.Fatalf("fallback scoring universe = %v, %v; want %v", got, err, accepted)
	}
}
