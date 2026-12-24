package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestRankMatchingReleaseShortlistUsesKnownCountBeforeStableID(t *testing.T) {
	t.Parallel()
	captured := []persistence.MatchingAcquisitionCapturedMember{
		{MemberID: domain.MediaVariantID{10}, Tags: json.RawMessage(`{"ALBUM":["Album"]}`)},
		{MemberID: domain.MediaVariantID{11}, Tags: json.RawMessage(`{"ALBUM":["Album"]}`)},
	}
	id := func(index int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", index) }
	header := func(index int, count *int) MatchingReleaseHeader {
		return MatchingReleaseHeader{
			MatchingRetrievalCandidate: MatchingRetrievalCandidate{ID: id(index), Title: "Album"},
			PositionCount:              count,
		}
	}
	headers := []MatchingReleaseHeader{
		header(1, intPointer(2)),  // exact known agreement
		header(100, nil),          // unknown count stays neutral
		header(10, intPointer(3)), // known distance 1
		header(11, intPointer(3)),
		header(12, intPointer(3)),
		header(0, intPointer(4)), // known distance 2, lowest release ID
		header(2, intPointer(4)),
		header(3, intPointer(4)),
		header(4, intPointer(4)),
		header(5, intPointer(4)),
		header(6, intPointer(4)),
		header(7, intPointer(4)),
		header(8, intPointer(4)),
		header(9, intPointer(4)),
	}
	expected := []string{id(1), id(100), id(10), id(11), id(12), id(0), id(2), id(3), id(4), id(5)}
	ranked, err := catalog.RankMatchingReleaseShortlist(captured, headers)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ranked, expected) {
		t.Fatalf("shortlist = %v, want %v", ranked, expected)
	}

	local, err := mbcatalog.RecoveryLocalHeader(id(1), json.RawMessage(`{
		"title":"Album","track-count":99,"normalized_tracks":[{},{}]
	}`))
	if err != nil || local.PositionCount == nil || *local.PositionCount != 2 {
		t.Fatalf("local header lost its normalized count: %+v, %v", local, err)
	}
	directInput := make([]musicbrainz.Entity, 0, len(headers)-2)
	for _, candidate := range headers[2:] {
		directInput = append(directInput, musicbrainz.Entity{
			ID: candidate.ID,
			Raw: json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Album","track-count":%d}`,
				candidate.ID, *candidate.PositionCount)),
		})
	}
	direct, err := mbcatalog.RecoveryReleaseHeaders(directInput)
	if err != nil || len(direct) != len(directInput) {
		t.Fatalf("release headers were truncated before ranking: %d, %v", len(direct), err)
	}
	// The ten-hit limit applies to recordings, including when one hit
	// contains more than ten distinct editions.
	wantNested := []string{id(1), id(100)}
	var editions strings.Builder
	for i := 101; i <= 111; i++ {
		wantNested = append(wantNested, id(i))
		fmt.Fprintf(&editions, `{"id":%q,"title":"Album","track-count":99},`, id(i))
	}
	recording := fmt.Sprintf(`{"id":%q,"releases":[%s
		{"id":%q,"title":"Album","media":[{"track-count":4}]},
		{"id":%q,"title":"Album"},
		{"id":%q}
	]}`, id(200), editions.String(), id(100), " "+id(1)+" ", id(100))
	page := musicbrainz.SearchResult{
		Raw: json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"recordings":[%s]}`, recording)),
	}
	nested, err := mbcatalog.RecoveryRecordingHeaders(page)
	if err != nil || len(nested) != len(wantNested) ||
		nested[1].Title != "Album" || nested[1].PositionCount != nil {
		t.Fatalf("recording search did not preserve distinct partial release headers: %+v, %v", nested, err)
	}
	for i, want := range wantNested {
		if nested[i].ID != want {
			t.Fatalf("nested release %d = %s, want %s", i, nested[i].ID, want)
		}
	}
	page.Raw = json.RawMessage(`{"count":11,"offset":0,"recordings":[` + strings.Repeat(recording+",", 10) + recording + `]}`)
	if _, err := mbcatalog.RecoveryRecordingHeaders(page); err == nil {
		t.Fatal("recording search accepted more than ten hits")
	}
	ranked, err = mbcatalog.RankRecoveryCandidates(captured, nested, direct, []MatchingReleaseHeader{local})
	if err != nil || !slices.Equal(ranked, expected) {
		t.Fatalf("combined shortlist = %v, %v; want %v", ranked, err, expected)
	}
	slices.Reverse(direct)
	slices.Reverse(nested)
	repeated, err := mbcatalog.RankRecoveryCandidates(captured, []MatchingReleaseHeader{local}, direct, nested)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(repeated, expected) {
		t.Fatalf("shortlist changed with input order: %v, want %v", repeated, expected)
	}
	captured[0].Tags = json.RawMessage(`{"ALBUM":["Album"],"DATE":["2001"],"CATALOGNUMBER":["Raw"]}`)
	captured[0].TagEncoding = json.RawMessage(`{"version":1,"automatic":{"version":1,"entries":[
		{"key":"DATE","index":0,"original":"2001","replacement":"2002"},
		{"key":"CATALOGNUMBER","index":0,"original":"Raw","replacement":"Corrected"}
	]}}`)
	raw, effective := header(1, intPointer(2)), header(2, intPointer(2))
	raw.Date, raw.CatalogNumbers = "2001", []string{"Raw"}
	effective.Date, effective.CatalogNumbers = "2002", []string{"Corrected"}
	ranked, err = catalog.RankMatchingReleaseShortlist(captured, []MatchingReleaseHeader{raw, effective})
	if err != nil || !slices.Equal(ranked, []string{id(2), id(1)}) {
		t.Fatalf("shortlist ignored corrected rank hints: %v, %v", ranked, err)
	}
	duplicates := []MatchingReleaseHeader{
		header(1, intPointer(2)),
		header(1, intPointer(2)),
	}
	if _, err := catalog.RankMatchingReleaseShortlist(captured, duplicates); err == nil {
		t.Fatal("duplicate canonical release IDs should be rejected")
	}
}
