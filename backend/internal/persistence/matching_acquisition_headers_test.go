package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestArtistReleaseHeadersTransitionScope(t *testing.T) {
	for _, tc := range []struct {
		name, current, next string
		want                bool
	}{
		{"header registration", MatchingAcquisitionArtistCatalogPage, "artist_release_headers", true},
		{"not admitted", "admitted", "artist_release_headers", false},
		{"not artist card", MatchingAcquisitionArtistCardLookup, "artist_release_headers", false},
		{"no repeat", "artist_release_headers", "artist_release_headers", false},
		{"no direct ranking", MatchingAcquisitionArtistCatalogPage, "catalog_ready", false},
		{"no ranking transition", "artist_release_headers", "catalog_ready", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validMatchingAcquisitionTransition(tc.current, tc.next, nil); got != tc.want {
				t.Fatalf("transition allowed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestArtistHeaderLookupPartition(t *testing.T) {
	const ready, missing, outside = "ready", "missing", "outside"
	for _, tc := range []struct {
		name        string
		requested   []string
		wantErr     bool
		wantChanged bool
	}{
		{name: "exact partition", requested: []string{missing}},
		{name: "newly usable requested card", requested: []string{ready, missing}, wantErr: true, wantChanged: true},
		{name: "omitted missing card", requested: []string{ready}, wantErr: true},
		{name: "lookup outside catalog", requested: []string{ready, missing, outside}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups := make(map[string]struct{}, len(tc.requested))
			for _, id := range tc.requested {
				lookups[id] = struct{}{}
			}
			err := validateArtistHeaderLookupPartition([]string{ready, missing}, lookups, map[string]bool{ready: true})
			if (err != nil) != tc.wantErr || errors.Is(err, ErrMatchingArtistHeaderInputsChanged) != tc.wantChanged {
				t.Fatalf("partition error = %v, want error %t, changed inputs %t", err, tc.wantErr, tc.wantChanged)
			}
		})
	}
}

func TestArtistReleaseHeadersRejectsUnboundCursor(t *testing.T) {
	artist, request := uuid.NewString(), uuid.New()
	key := "artist-discography:" + artist
	ref := MatchingCanonicalEntityRef{Kind: "artist", MBID: artist, ContentRevision: 1}
	cursor, _ := json.Marshal(map[string]any{"canonical_mode": "canonical_artist_v1", "artist_mbid": artist,
		"artist_ref": ref, "next_offset": 0, "next_request_id": request, "next_cache_key": key})
	priorInput, _ := json.Marshal(map[string]any{"artist_mbid": artist, "offset": 0, "limit": 100})
	output := map[string]any{"canonical_mode": "canonical_artist_v1", "artist_mbid": artist, "artist_ref": ref,
		"discography_ref":    MatchingCanonicalDiscographyRef{ArtistMBID: artist, ContentRevision: 1},
		"catalog_request_id": request, "catalog_cache_key": key, "lookups": []any{}}
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		input  json.RawMessage
	}{
		{"wrong input", func(map[string]any) {}, json.RawMessage(`{}`)},
		{"wrong request", func(m map[string]any) { m["catalog_request_id"] = uuid.New() }, cursor},
		{"wrong artist", func(m map[string]any) { m["artist_mbid"] = uuid.NewString() }, cursor},
		{"wrong revision", func(m map[string]any) { m["discography_ref"] = MatchingCanonicalDiscographyRef{ArtistMBID: artist} }, cursor},
		{"missing lookup manifest", func(m map[string]any) { delete(m, "lookups") }, cursor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copyOutput := make(map[string]any, len(output))
			for key, value := range output {
				copyOutput[key] = value
			}
			tc.mutate(copyOutput)
			raw, _ := json.Marshal(copyOutput)
			err := validateCanonicalArtistHeadersAdvance(context.Background(), bun.Tx{}, uuid.New(),
				MatchingAcquisitionPhase{Input: priorInput, Output: cursor}, MatchingAcquisitionPhase{Input: tc.input, Output: raw},
				matchingAcquisitionResponseProvenance{RequestID: request, CacheKey: key}, matchingAcquisitionSourceFence{}, nil)
			if err == nil {
				t.Fatal("unbound cursor accepted")
			}
		})
	}
}
