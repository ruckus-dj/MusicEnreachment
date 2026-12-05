package service

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type canonicalArtistProviderFixture struct {
	matchingAcquisitionProviderFixture
	data persistence.MatchingCanonicalData
}

func (provider *canonicalArtistProviderFixture) PrepareOperation(ctx context.Context, kind, id string, offset, limit int, refresh bool) (*persistence.Operation, error) {
	if kind == "release_lookup" {
		key := "release-lookup:" + id
		child := persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", ProviderCacheKey: &key}
		provider.prepared = append(provider.prepared, child)
		return &provider.prepared[len(provider.prepared)-1], nil
	}
	return provider.matchingAcquisitionProviderFixture.PrepareOperation(ctx, kind, id, offset, limit, refresh)
}

func (provider *canonicalArtistProviderFixture) ReadCanonicalMatchingData(_ context.Context, _ persistence.MatchingCanonicalScope, _ []persistence.MatchingCanonicalKey, _ []string) (persistence.MatchingCanonicalData, error) {
	return provider.data, nil
}

type canonicalArtistRepositoryFixture struct {
	matchingAcquisitionRepositoryFixture
	hydration persistence.MatchingAcquisitionPhase
}

func (repository *canonicalArtistRepositoryFixture) StartMatchingReleaseHydrationForDelivery(_ context.Context, _ persistence.RiverInserter, _ uuid.UUID, _ int, _ int64, _ persistence.MatchingDeliveryClaim, _ int64, phase persistence.MatchingAcquisitionPhase, _ []persistence.MatchingProviderRequest) (bool, error) {
	repository.hydration = phase
	return true, nil
}

func TestCanonicalArtistHeaderWave(t *testing.T) {
	for _, missing := range []int{0, 12} {
		t.Run(fmt.Sprintf("missing_%d", missing), func(t *testing.T) {
			artist := "11111111-1111-4111-8111-111111111111"
			scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
			artistRef := persistence.MatchingCanonicalEntityRef{Kind: "artist", MBID: artist, ContentRevision: 3}
			catalog := persistence.ArtistDiscographySnapshot{Key: persistence.ArtistDiscographyKey{ProviderSourceID: scope.ProviderSourceID, ConfigurationIdentity: scope.ConfigurationIdentity, ArtistMBID: artist}, ReleaseKeys: []string{}, ReleaseHints: []persistence.ArtistDiscographyReleaseHint{}, ContentRevision: 7, LastVerifiedAt: time.Now()}
			data := persistence.MatchingCanonicalData{Dependencies: persistence.MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope, Entities: []persistence.MatchingCanonicalEntityRef{artistRef}, Discographies: []persistence.MatchingCanonicalDiscographyRef{{ArtistMBID: artist, ContentRevision: 7}}}, Entities: []persistence.MatchingCanonicalEntity{{Ref: artistRef, Fields: json.RawMessage(`{"name":"Fixture Artist"}`)}}}
			for i := 0; i < 12; i++ {
				id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
				catalog.ReleaseKeys = append(catalog.ReleaseKeys, id)
				catalog.ReleaseHints = append(catalog.ReleaseHints, persistence.ArtistDiscographyReleaseHint{ReleaseID: id})
				ref := persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: id, ContentRevision: 1}
				data.Entities = append(data.Entities, persistence.MatchingCanonicalEntity{Ref: ref, Fields: json.RawMessage(`{"title":"Fixture Album"}`)})
				data.Dependencies.Entities = append(data.Dependencies.Entities, ref)
				if i < missing {
					data.Missing = append(data.Missing, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
				}
			}
			data.Discographies = []persistence.ArtistDiscographySnapshot{catalog}
			provider := &canonicalArtistProviderFixture{data: data}
			if missing != 0 {
				provider.data.Entities = append([]persistence.MatchingCanonicalEntity(nil), data.Entities[:1]...)
				provider.data.Dependencies.Entities = append([]persistence.MatchingCanonicalEntityRef(nil), data.Dependencies.Entities[:1]...)
			}
			repository := &canonicalArtistRepositoryFixture{}
			service := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
			requestID, runID := uuid.New(), uuid.New()
			payload, _ := json.Marshal(catalog)
			cursor, _ := json.Marshal(map[string]any{"canonical_mode": "canonical_artist_v1", "artist_mbid": artist, "artist_ref": artistRef, "next_offset": 0, "next_request_id": requestID, "next_cache_key": "artist-discography:" + artist})
			repository.snapshot = persistence.MatchingAcquisitionSnapshot{Phase: persistence.MatchingAcquisitionArtistCatalogPage, Intent: persistence.MatchingAcquisitionIntent{SchemaVersion: 2}, Input: json.RawMessage(fmt.Sprintf(`{"artist_mbid":%q,"offset":0,"limit":100}`, artist)), Output: cursor}
			repository.acceptArtistResponse(requestID, "provider_artist_release_browse", "artist-discography:"+artist, payload)
			if _, _, err := service.Advance(context.Background(), runID, 1, 1, persistence.MatchingDeliveryClaim{}); err != nil {
				t.Fatal(err)
			}
			var wave artistHeaderWave
			if json.Unmarshal(repository.snapshot.Output, &wave) != nil || len(wave.Lookups) != missing || repository.snapshot.Phase != "artist_release_headers" {
				t.Fatalf("unexpected wave: %s", repository.snapshot.Output)
			}
			for _, lookup := range wave.Lookups {
				repository.acceptArtistResponse(lookup.RequestID, "provider_release_lookup", lookup.CacheKey, nil)
				repository.artistResponses[lookup.RequestID].Role = "canonical_header"
				repository.artistResponses[lookup.RequestID].Canonical = &persistence.MatchingCanonicalDependencies{
					SchemaVersion: 1, Scope: scope,
					Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: lookup.ReleaseID, ContentRevision: 1}},
					Discographies: []persistence.MatchingCanonicalDiscographyRef{},
				}
			}
			data.Missing = nil
			provider.data = data
			if _, _, err := service.Advance(context.Background(), runID, 1, 1, persistence.MatchingDeliveryClaim{}); err != nil {
				t.Fatal(err)
			}
			var proof struct {
				Ranked []string `json:"ranked_release_ids"`
			}
			if json.Unmarshal(repository.hydration.Input, &proof) != nil || len(proof.Ranked) != 10 {
				t.Fatalf("expected ten ranked canonical headers, got %s", repository.hydration.Input)
			}
		})
	}
}
