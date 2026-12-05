package persistence

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMatchingDiscographyReceiptMatches(t *testing.T) {
	artist, release, source, request := uuid.NewString(), uuid.NewString(), uuid.New(), uuid.New()
	snapshot := ArtistDiscographySnapshot{
		Key:         ArtistDiscographyKey{ProviderSourceID: source, ConfigurationIdentity: "config", ArtistMBID: artist},
		ReleaseKeys: []string{release}, ReleaseHints: []ArtistDiscographyReleaseHint{{ReleaseID: release}},
		ContentRevision: 3, LastVerifiedAt: time.Now(),
	}
	encode := func(value any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	payload := encode(snapshot)
	input := encode(map[string]any{"artist_mbid": artist, "offset": 0, "limit": 100})
	key := "artist-discography:" + artist
	previous := encode(map[string]any{"artist_mbid": artist, "next_offset": 0, "next_request_id": request, "next_cache_key": key})
	provenance := matchingAcquisitionResponseProvenance{RequestID: request, CacheKey: key}
	result := map[string]any{"artist_mbid": artist, "complete": true, "catalog_count": 1, "covered_releases": 1, "next_offset": 1, "release_ids": []string{release}, "catalog_revision": 3}
	check := func() bool {
		return matchingDiscographyReceiptMatches(payload, input, encode(result), previous, provenance, source, "config")
	}
	if !check() {
		t.Fatal("valid compound receipt rejected")
	}
	for _, tc := range []struct {
		name  string
		key   string
		value any
	}{
		{"wrong revision", "catalog_revision", 4},
		{"wrong membership", "release_ids", []string{uuid.NewString()}},
		{"wrong count", "catalog_count", 2},
		{"incomplete", "complete", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := result[tc.key]
			result[tc.key] = tc.value
			defer func() { result[tc.key] = old }()
			if check() {
				t.Fatal("invalid receipt accepted")
			}
		})
	}
	if matchingDiscographyReceiptMatches(payload, input, encode(result), previous, provenance, uuid.New(), "config") {
		t.Fatal("wrong source accepted")
	}
}
