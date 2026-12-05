package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMatchingFallbackCanonicalShortlist(t *testing.T) {
	analysis := uuid.New()
	captures := []persistence.IncomingGroupingCapture{{
		VariantID: uuid.New(), WorkID: uuid.New(), LocationID: uuid.New(), RootID: uuid.New(),
		CaptureAnalysisID: &analysis, Ready: true, RelativePath: "one.flac",
		ConfiguredPath: "/music", InventoryPath: "/music",
		Tags: json.RawMessage(`{"ALBUM":["Alpha"],"TITLE":["One"]}`),
	}}
	var releases []map[string]string
	data := persistence.MatchingCanonicalData{}
	for i := 1; i <= 11; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		releases = append(releases, map[string]string{"id": id, "title": "misleading search title"})
		title := "Elsewhere"
		if i == 11 {
			title = "Alpha"
		}
		entity := canonicalShortlistEntity("release", id, fmt.Sprintf(`{"title":%q}`, title))
		data.Entities = append(data.Entities, entity)
		data.Dependencies.Entities = append(data.Dependencies.Entities, entity.Ref)
	}
	payload, err := json.Marshal(map[string]any{"count": 1, "offset": 0, "recordings": []any{
		map[string]any{"id": "00000000-0000-4000-8000-000000000100", "releases": releases},
	}})
	if err != nil {
		t.Fatal(err)
	}
	shortlist, err := matchingFallbackCanonicalShortlist("provider_recording_search", payload, captures, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(shortlist.ReleaseIDs) != 11 || len(shortlist.RankedReleaseIDs) != 10 ||
		!slices.Contains(shortlist.RankedReleaseIDs, releases[10]["id"]) {
		t.Fatalf("canonical title did not determine shortlist: %+v", shortlist)
	}
	incomplete := data
	incomplete.Missing = []persistence.MatchingCanonicalKey{{Kind: "release", MBID: releases[10]["id"]}}
	if _, err := matchingFallbackCanonicalShortlist("provider_recording_search", payload, captures, incomplete); err == nil {
		t.Fatal("missing canonical release accepted")
	}
	incomplete = data
	incomplete.Dependencies.Entities = data.Dependencies.Entities[:10]
	if _, err := matchingFallbackCanonicalShortlist("provider_recording_search", payload, captures, incomplete); err == nil {
		t.Fatal("missing canonical reference accepted")
	}
}
