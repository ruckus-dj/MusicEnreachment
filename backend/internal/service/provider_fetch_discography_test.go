package service

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

func TestValidateDiscographyPage(t *testing.T) {
	const prior = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	next := musicbrainz.Entity{ID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}
	oversized := make([]musicbrainz.Entity, 101)
	for i := range oversized {
		oversized[i].ID = fmt.Sprintf("%08x-0000-4000-8000-000000000000", i+1)
	}
	for _, tc := range []struct {
		name    string
		page    musicbrainz.SearchResult
		total   int
		resumed bool
		restart bool
		wantErr error
	}{
		{"empty", musicbrainz.SearchResult{}, -1, false, false, nil},
		{"last", musicbrainz.SearchResult{Count: 101, Offset: 100, Items: []musicbrainz.Entity{next}}, 101, true, false, nil},
		{"wrong offset before drift", musicbrainz.SearchResult{Count: 102, Offset: 99}, 101, true, false, ErrInvalidArtistDiscographyEvidence},
		{"larger than limit", musicbrainz.SearchResult{Count: 101, Items: oversized}, -1, false, false, ErrInvalidArtistDiscographyEvidence},
		{"past total", musicbrainz.SearchResult{Items: []musicbrainz.Entity{next}}, -1, false, false, ErrInvalidArtistDiscographyEvidence},
		{"empty before end", musicbrainz.SearchResult{Count: 1}, -1, false, false, ErrInvalidArtistDiscographyEvidence},
		{"short before end", musicbrainz.SearchResult{Count: 2, Items: []musicbrainz.Entity{next}}, -1, false, false, ErrInvalidArtistDiscographyEvidence},
		{"invalid id", musicbrainz.SearchResult{Count: 101, Offset: 100, Items: []musicbrainz.Entity{{ID: "bad"}}}, 101, true, false, ErrInvalidArtistDiscographyEvidence},
		{"duplicate on page", musicbrainz.SearchResult{Count: 102, Offset: 100, Items: []musicbrainz.Entity{next, next}}, 102, true, false, ErrInvalidArtistDiscographyEvidence},
		{"changed total", musicbrainz.SearchResult{Count: 102, Offset: 100}, 101, true, true, nil},
		{"changed again", musicbrainz.SearchResult{Count: 102, Offset: 100}, 101, false, false, ErrInvalidArtistDiscographyEvidence},
		{"overlap", musicbrainz.SearchResult{Count: 101, Offset: 100, Items: []musicbrainz.Entity{{ID: strings.ToUpper(prior)}}}, 101, true, true, nil},
		{"overlap again", musicbrainz.SearchResult{Count: 101, Offset: 100, Items: []musicbrainz.Entity{{ID: prior}}}, 101, false, false, ErrInvalidArtistDiscographyEvidence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offset := 0
			seen := map[string]struct{}{}
			if tc.total >= 0 {
				offset = 100
				seen[prior] = struct{}{}
			}
			restart, err := validateDiscographyPage(tc.page, offset, tc.total, seen, tc.resumed)
			if restart != tc.restart || !errors.Is(err, tc.wantErr) {
				t.Fatalf("restart=%v err=%v, want %v, %v", restart, err, tc.restart, tc.wantErr)
			}
		})
	}
}
