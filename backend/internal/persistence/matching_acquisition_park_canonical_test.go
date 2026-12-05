package persistence

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCanonicalEmptyArtistCatalogProof(t *testing.T) {
	artist := uuid.NewString()
	source := matchingAcquisitionSourceFence{SourceID: uuid.New(), Identity: "config"}
	cardID, catalogID := uuid.New(), uuid.New()
	cardKey, catalogKey := "artist-lookup:"+artist, "artist-discography:"+artist
	cardProvenance := matchingAcquisitionResponseProvenance{RequestID: cardID, CacheKey: cardKey}
	catalogProvenance := matchingAcquisitionResponseProvenance{RequestID: catalogID, CacheKey: catalogKey}
	ref := MatchingCanonicalEntityRef{Kind: "artist", MBID: artist, ContentRevision: 7}
	encode := func(value any) json.RawMessage {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	cardPhase := MatchingAcquisitionPhase{Output: encode(map[string]any{"canonical_mode": "canonical_artist_v1", "artist_mbid": artist, "next_request_id": cardID, "next_cache_key": cardKey})}
	page := MatchingAcquisitionPhase{
		Input:  encode(map[string]any{"artist_mbid": artist, "offset": 0, "limit": 100}),
		Output: encode(map[string]any{"canonical_mode": "canonical_artist_v1", "artist_mbid": artist, "artist_ref": ref, "next_offset": 0, "complete": false, "next_request_id": catalogID, "next_cache_key": catalogKey}),
	}
	search := encode(map[string]any{"artists": []any{map[string]any{"id": artist}}})
	card := MatchingArtistResponse{Kind: "provider_artist_lookup", Payload: encode(map[string]any{"id": artist, "name": "Artist", "sort-name": "Artist"}), Canonical: &MatchingCanonicalDependencies{
		SchemaVersion: 1, Scope: MatchingCanonicalScope{ProviderSourceID: source.SourceID, ConfigurationIdentity: source.Identity},
		Entities: []MatchingCanonicalEntityRef{ref}, Discographies: []MatchingCanonicalDiscographyRef{},
	}}
	snapshot := ArtistDiscographySnapshot{Key: ArtistDiscographyKey{ProviderSourceID: source.SourceID, ConfigurationIdentity: source.Identity, ArtistMBID: artist},
		ReleaseKeys: []string{}, ReleaseHints: []ArtistDiscographyReleaseHint{}, ContentRevision: 4, LastVerifiedAt: time.Now().UTC()}
	check := func(snapshot ArtistDiscographySnapshot, search json.RawMessage, provenance matchingAcquisitionResponseProvenance) (MatchingCanonicalDependencies, bool) {
		return canonicalEmptyArtistCatalogProof(cardPhase, page, search, card, cardProvenance, encode(snapshot), provenance, source)
	}
	deps, ok := check(snapshot, search, catalogProvenance)
	if !ok || len(deps.Entities) != 1 || deps.Entities[0] != ref || len(deps.Discographies) != 1 || deps.Discographies[0].ContentRevision != 4 {
		t.Fatalf("valid empty catalog proof = %+v, %v", deps, ok)
	}
	for _, tt := range []struct {
		name     string
		mutate   func(*ArtistDiscographySnapshot)
		search   json.RawMessage
		response matchingAcquisitionResponseProvenance
	}{
		{name: "nonempty", mutate: func(s *ArtistDiscographySnapshot) {
			id := uuid.NewString()
			s.ReleaseKeys = []string{id}
			s.ReleaseHints = []ArtistDiscographyReleaseHint{{ReleaseID: id}}
		}},
		{name: "unverified", mutate: func(s *ArtistDiscographySnapshot) { s.LastVerifiedAt = time.Time{} }},
		{name: "unversioned", mutate: func(s *ArtistDiscographySnapshot) { s.ContentRevision = 0 }},
		{name: "foreign source", mutate: func(s *ArtistDiscographySnapshot) { s.Key.ProviderSourceID = uuid.New() }},
		{name: "foreign configuration", mutate: func(s *ArtistDiscographySnapshot) { s.Key.ConfigurationIdentity = "other" }},
		{name: "foreign artist", mutate: func(s *ArtistDiscographySnapshot) { s.Key.ArtistMBID = uuid.NewString() }},
		{name: "not top search", search: encode(map[string]any{"artists": []any{map[string]any{"id": uuid.NewString()}}})},
		{name: "foreign receipt", response: matchingAcquisitionResponseProvenance{RequestID: uuid.New(), CacheKey: catalogKey}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changed := snapshot
			if tt.mutate != nil {
				tt.mutate(&changed)
			}
			query := search
			if tt.search != nil {
				query = tt.search
			}
			provenance := catalogProvenance
			if tt.response.RequestID != uuid.Nil {
				provenance = tt.response
			}
			if _, ok := check(changed, query, provenance); ok {
				t.Fatal("invalid catalog proof accepted")
			}
		})
	}
	t.Run("artist revision differs from accepted card", func(t *testing.T) {
		changed := card
		deps := *card.Canonical
		deps.Entities = []MatchingCanonicalEntityRef{{Kind: "artist", MBID: artist, ContentRevision: ref.ContentRevision + 1}}
		changed.Canonical = &deps
		if _, ok := canonicalEmptyArtistCatalogProof(cardPhase, page, search, changed, cardProvenance, encode(snapshot), catalogProvenance, source); ok {
			t.Fatal("different artist revision accepted")
		}
	})
}
