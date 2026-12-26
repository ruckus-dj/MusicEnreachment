package lrclib

import (
	"context"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestLookupRetriesOriginalCreditAfterInstrumental(t *testing.T) {
	query := Metadata{Artist: "A; B", FallbackArtist: "A feat. B", Title: "Track", Album: "Album", Duration: 123}
	first := LookupResult{Outcome: LookupInstrumental, Track: Track{ID: 1, Instrumental: true}}
	second := LookupResult{Outcome: LookupNoSyncedLyrics, Track: Track{ID: 2, PlainLyrics: "fixture"}}
	for _, tc := range []struct {
		kind domain.LyricsType
		want LookupResult
	}{
		{domain.Any, second},
		{domain.Synced, first},
	} {
		var artists []string
		provider := Provider{Load: func(_ context.Context, request Metadata, _ domain.CatalogMode) (LookupResult, error) {
			artists = append(artists, request.Artist)
			if len(artists) == 1 {
				return first, nil
			}
			return second, nil
		}}
		got, err := provider.Lookup(t.Context(), query, domain.Default, tc.kind)
		if len(artists) != 2 || artists[0] != query.Artist || artists[1] != query.FallbackArtist {
			t.Fatalf("mode %v: requested artists %q", tc.kind, artists)
		}
		if err != nil || got != tc.want {
			t.Errorf("mode %v: result=%+v err=%v", tc.kind, got, err)
		}
	}
}
