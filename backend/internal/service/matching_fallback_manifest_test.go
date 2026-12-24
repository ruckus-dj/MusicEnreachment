package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func TestFallbackSearchReleaseKeysExpandsReleaseUnion(t *testing.T) {
	const recordingPrefix = "1111111111114111811111111111"
	const releasePrefix = "2222222222224222822222222222"
	var recordings []string
	for hit := 0; hit < 10; hit++ {
		var releases []string
		for offset := 0; offset < 2; offset++ {
			release := fmt.Sprintf("%s%04x", releasePrefix, 0x10+hit+offset)
			// Deliberately vary provider casing; UUID identity is case-insensitive.
			if hit == 0 && offset == 0 {
				release = strings.ToUpper(release)
			}
			releases = append(releases, fmt.Sprintf(`{"id":%q,"score":0}`, release))
		}
		if hit == 9 {
			releases = append(releases, fmt.Sprintf(`{"id":%q,"score":37}`, fmt.Sprintf("%s%04x", releasePrefix, 0x1b)))
		}
		recordingID := fmt.Sprintf("%s%04x", recordingPrefix, hit)
		recordings = append(recordings, fmt.Sprintf(`{"id":%q,"score":%d,"releases":[%s]}`, recordingID, hit, strings.Join(releases, ",")))
	}
	payload := json.RawMessage(fmt.Sprintf(`{"count":10,"offset":0,"recordings":[%s]}`, strings.Join(recordings, ",")))
	plan := policy.PlanISRCRecovery([]map[string][]string{{"ISRC": {"XXAAA2600001"}}}, nil)
	if plan.RecordingSearch == nil {
		t.Fatal("missing ISRC did not plan a recording search")
	}
	kind, _, ok := policy.ProviderKindForFallbackStage(plan.RecordingSearch.Kind)
	if !ok || kind != "provider_recording_search" {
		t.Fatalf("ISRC recovery planned %q instead of a recording search", kind)
	}
	ids, err := persistence.FallbackSearchReleaseIDs(kind, payload)
	if err != nil {
		t.Fatalf("persistence.FallbackSearchReleaseIDs() error = %v", err)
	}
	if len(ids) != 12 {
		t.Fatalf("got %d distinct release IDs, want 12: %v", len(ids), ids)
	}
	headers, err := mbcatalog.RecoveryRecordingHeaders(musicbrainz.SearchResult{Raw: payload})
	if err != nil || len(headers) != len(ids) {
		t.Fatalf("recovery expanded %d of %d releases: %v", len(headers), len(ids), err)
	}
	for i, id := range ids {
		want := fmt.Sprintf("22222222-2222-4222-8222-22222222%04x", 0x10+i)
		if id != want || headers[i].ID != want {
			t.Fatalf("release %d: fallback %q, recovery %q, want %q", i, id, headers[i].ID, want)
		}
	}
}

func TestFallbackSearchReleaseKeysRejectsMalformedRecordingMBID(t *testing.T) {
	payload := json.RawMessage(`{"count":1,"offset":0,"recordings":[{"id":"not-a-uuid","releases":[]}]}`)
	if _, err := persistence.FallbackSearchReleaseIDs("provider_recording_search", payload); err == nil {
		t.Fatal("persistence.FallbackSearchReleaseIDs() accepted malformed recording MBID")
	}
}
