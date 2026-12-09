package persistence

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestMatchingFallbackUniverseProjectsSearchHits(t *testing.T) {
	payload := json.RawMessage(`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-0000000000AA","title":"search title must not be authority","score":93,"releases":[{"id":"00000000-0000-4000-8000-000000000002","title":"wrong"},{"id":"00000000-0000-4000-8000-000000000003"}]}]}`)
	manifest, err := matchingFallbackUniverseFromPayload("provider_recording_search", payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "title") || len(manifest.ReleaseIDs) != 2 || len(manifest.Hits) != 1 ||
		len(manifest.Hits[0].ReleaseIDs) != 2 || manifest.Hits[0].Score == nil || *manifest.Hits[0].Score != 93 {
		t.Fatalf("unexpected universe: %s", raw)
	}
	if manifest.Hits[0].ID != "00000000-0000-4000-8000-0000000000aa" {
		t.Fatalf("hit ID was not canonicalized: %s", manifest.Hits[0].ID)
	}
}

func TestMatchingFallbackUniverseRecordingHitCanExpandPastTen(t *testing.T) {
	var releases []string
	for i := 1; i <= 12; i++ {
		releases = append(releases, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d"}`, i))
	}
	payload := json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-000000000100","releases":[%s]}]}`, strings.Join(releases, ",")))
	manifest, err := matchingFallbackUniverseFromPayload("provider_recording_search", payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.ReleaseIDs) != 12 || len(manifest.Hits[0].ReleaseIDs) != 12 || manifest.Hits[0].Score != nil {
		t.Fatalf("unexpected expanded universe: %+v", manifest)
	}
}
