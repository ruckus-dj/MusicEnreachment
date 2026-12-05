package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type canonicalSealRepository struct {
	matchingAcquisitionRepositoryFixture
	seal *persistence.MatchingAcquisitionSealRequest
}

func (repository *canonicalSealRepository) GetMatchingAcquisitionCatalogCacheKeys(context.Context, uuid.UUID) ([]string, error) {
	return []string{"artist-discography:fixture"}, nil
}

func (repository *canonicalSealRepository) SealMatchingAcquisitionEvaluation(_ context.Context, _ persistence.RiverInserter, _ uuid.UUID, request persistence.MatchingAcquisitionSealRequest) (int64, bool, error) {
	repository.seal = &request
	return 1, true, nil
}

func TestCanonicalArtistHydrationSeal(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict_%t", conflict), func(t *testing.T) {
			artist := "11111111-1111-4111-8111-111111111111"
			recording := "22222222-2222-4222-8222-222222222222"
			ids := []string{"33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"}
			scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
			header := persistence.MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope,
				Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "artist", MBID: artist, ContentRevision: 1}, {Kind: "release", MBID: ids[0], ContentRevision: 1}, {Kind: "release", MBID: ids[1], ContentRevision: 1}},
				Discographies: []persistence.MatchingCanonicalDiscographyRef{{ArtistMBID: artist, ContentRevision: 1}}}
			repository := &canonicalSealRepository{}
			lookups := make([]artistHeaderLookup, 0, len(ids))
			for i, id := range ids {
				requestID := uuid.New()
				key := "release-lookup:" + id
				payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Album","media":[]}`, id))
				repository.acceptArtistResponse(requestID, "provider_release_lookup", key, payload)
				revision := int64(1)
				if conflict && i == 1 {
					revision = 2
				}
				deps := &persistence.MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope,
					Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "recording", MBID: recording, ContentRevision: revision}, {Kind: "release", MBID: id, ContentRevision: 1}},
					Discographies: []persistence.MatchingCanonicalDiscographyRef{}}
				repository.artistResponses[requestID].Projection = &persistence.ProviderMatchingSnapshot{
					Source:    persistence.ProviderSource{ID: scope.ProviderSourceID, ConfigurationIdentity: scope.ConfigurationIdentity},
					Releases:  []persistence.MatchingRelease{{ProviderKey: id, Complete: true}},
					Responses: map[string]*persistence.ProviderCachedResponse{key: {Payload: payload}}, CanonicalDependencies: deps,
				}
				lookups = append(lookups, artistHeaderLookup{ReleaseID: id, RequestID: requestID, CacheKey: key})
			}
			input, _ := json.Marshal(map[string]any{"canonical_mode": "canonical_artist_v1", "canonical_dependencies": header, "ranked_release_ids": []string{ids[1], ids[0]}})
			output, _ := json.Marshal(map[string]any{"canonical_mode": "canonical_artist_v1", "lookups": lookups})
			snapshot := persistence.MatchingAcquisitionSnapshot{Phase: persistence.MatchingAcquisitionReleaseHydration, Input: input, Output: output,
				Intent: persistence.MatchingAcquisitionIntent{SchemaVersion: 2, Targets: []persistence.MatchingTarget{{GroupID: uuid.New()}}}}
			service := NewMatchingAcquisitionService(repository, &matchingAcquisitionProviderFixture{}, matchingAcquisitionRiverFixture{})
			_, _, err := service.sealReleaseHydration(context.Background(), snapshot, uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{})
			if conflict {
				if !errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) ||
					!errors.Is(err, ErrMatchingAcquisitionReceiptMissing) || repository.seal != nil {
					t.Fatalf("conflicting receipt must not seal: %v", err)
				}
				return
			}
			if err != nil || repository.seal == nil || repository.seal.Input.CanonicalDependencies == nil {
				t.Fatalf("canonical seal failed: %v", err)
			}
			if len(repository.seal.Input.CanonicalDependencies.Entities) != 4 ||
				repository.seal.Input.ReleaseIDs[0] != ids[0] || repository.seal.Input.ReleaseIDs[1] != ids[1] {
				t.Fatalf("incorrect canonical seal: %+v", repository.seal.Input)
			}
		})
	}
}

func TestArtistHydrationRejectsUnmarkedManifest(t *testing.T) {
	repository := &canonicalSealRepository{}
	service := NewMatchingAcquisitionService(repository, &matchingAcquisitionProviderFixture{}, matchingAcquisitionRiverFixture{})
	snapshot := persistence.MatchingAcquisitionSnapshot{
		Input:  json.RawMessage(`{"release_ids":["33333333-3333-4333-8333-333333333333"]}`),
		Output: json.RawMessage(`{"lookups":[]}`),
	}
	changed, _, err := service.sealReleaseHydration(context.Background(), snapshot, uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{})
	if err == nil || changed || repository.seal != nil {
		t.Fatalf("unmarked hydration sealed: changed=%v err=%v", changed, err)
	}
}
