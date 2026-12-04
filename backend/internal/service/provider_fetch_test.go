package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestReleaseURLRelationsReusesLookup(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name        string
		cached      *persistence.ProviderCachedResponse
		wantLookups int
		wantURL     string
	}{
		{name: "present", cached: &persistence.ProviderCachedResponse{FetchedAt: &now, Payload: json.RawMessage(`{"relations":[{"type":"streaming","url":{"resource":"https://example.org/album"}}]}`)}, wantURL: "https://example.org/album"},
		{name: "empty", cached: &persistence.ProviderCachedResponse{FetchedAt: &now, Payload: json.RawMessage(`{"relations":[]}`)}},
		{name: "omitted", cached: &persistence.ProviderCachedResponse{FetchedAt: &now, Payload: json.RawMessage(`{"id":"id"}`)}},
		{name: "in flight", cached: &persistence.ProviderCachedResponse{}, wantLookups: 1, wantURL: "https://example.org/album"},
		{name: "missing response", wantLookups: 1, wantURL: "https://example.org/album"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookups := 0
			relations, err := releaseURLRelations(
				t.Context(), "ABC",
				func(_ context.Context, key string) (*persistence.ProviderCachedResponse, error) {
					if key != "release-url-lookup-v1:abc" {
						t.Errorf("cache key = %q", key)
					}
					return tt.cached, nil
				},
				func(_ context.Context, id string) (musicbrainz.LookupResult, error) {
					lookups++
					return musicbrainz.LookupResult{Raw: json.RawMessage(`{"relations":[{"type":"streaming","url":{"resource":"https://example.org/album"}}]}`)}, nil
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			if lookups != tt.wantLookups {
				t.Errorf("lookups = %d, want %d", lookups, tt.wantLookups)
			}
			if tt.wantURL == "" {
				if len(relations) != 0 {
					t.Errorf("relations = %+v, want none", relations)
				}
			} else if len(relations) != 1 || relations[0].URL != tt.wantURL {
				t.Errorf("relations = %+v, want URL %q", relations, tt.wantURL)
			}
		})
	}
}
