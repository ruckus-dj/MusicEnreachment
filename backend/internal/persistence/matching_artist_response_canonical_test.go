package persistence

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestAppendCanonicalArtistProjection(t *testing.T) {
	sourceID, providerID, releaseID := uuid.New(), uuid.New(), uuid.New()
	key := "release-lookup:" + releaseID.String()
	payload := json.RawMessage(`{"id":"` + releaseID.String() + `"}`)
	deps := MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope:         MatchingCanonicalScope{ProviderSourceID: sourceID, ConfigurationIdentity: "config"},
		Entities:      []MatchingCanonicalEntityRef{{Kind: "release", MBID: releaseID.String(), ContentRevision: 1}},
		Discographies: []MatchingCanonicalDiscographyRef{},
	}
	receipt := &MatchingArtistResponse{
		Kind: "provider_release_lookup", CacheKey: key, Payload: payload,
		Projection: &ProviderMatchingSnapshot{
			Source: ProviderSource{ID: sourceID, ProviderID: providerID, ConfigurationIdentity: "config"},
			Releases: []catalogdb.MatchingRelease{{
				ID: uuid.New(), ProviderKey: releaseID.String(), Complete: true, Name: "Release",
				Fields: json.RawMessage(`{"artist-credit":[],"normalized_artist_credits":[],"media":[],"normalized_tracks":[]}`),
			}},
			Responses: map[string]*ProviderCachedResponse{key: {
				ProviderSourceID: sourceID, ProviderID: providerID, CacheKey: key, Payload: payload,
			}},
			CanonicalDependencies: &deps, ReleaseProjectionVersion: 1,
			ProjectionEntities: []MatchingProjectionEntity{{Kind: "release", ProviderKey: releaseID.String()}},
		},
	}
	result := ProviderMatchingSnapshot{Responses: make(map[string]*ProviderCachedResponse)}
	var sets []MatchingCanonicalDependencies
	if err := appendCanonicalArtistProjection(&result, make(map[MatchingCanonicalKey]MatchingProjectionEntity), &sets, receipt, sourceID, providerID, "config", releaseID.String()); err != nil {
		t.Fatal(err)
	}
	if len(result.Releases) != 1 || result.Responses[key] == nil || len(sets) != 1 || sets[0].Entities[0] != deps.Entities[0] {
		t.Fatal("selected owned projection and dependencies were not preserved")
	}
	if err := appendCanonicalArtistProjection(&result, nil, &sets, receipt, uuid.New(), providerID, "config", releaseID.String()); err == nil {
		t.Fatal("cross-source receipt was accepted")
	}
	receipt.Projection.ReleaseProjectionVersion = 0
	if _, err := receipt.Projection.SelectedReleaseDependencies(releaseID.String()); err == nil {
		t.Fatal("unversioned projection accepted")
	}
	receipt.Projection.ReleaseProjectionVersion = 1
	receipt.Role = "canonical_header"
	if err := appendCanonicalArtistProjection(&result, nil, &sets, receipt, sourceID, providerID, "config", releaseID.String()); err == nil {
		t.Fatal("compact header was accepted as a full lookup")
	}
	receipt.Role = ""
	receipt.Projection.CanonicalDependencies = nil
	if err := appendCanonicalArtistProjection(&result, nil, &sets, receipt, sourceID, providerID, "config", releaseID.String()); err == nil {
		t.Fatal("unversioned lookup was accepted as canonical")
	}
}
