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
			if _, _, err := service.AdvanceDelivery(context.Background(), runID, 1, 1, persistence.MatchingDeliveryClaim{}, 0); err != nil {
				t.Fatal(err)
			}
			var wave persistence.MatchingArtistHydrationOutput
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
			if _, _, err := service.AdvanceDelivery(context.Background(), runID, 1, 1, persistence.MatchingDeliveryClaim{}, 0); err != nil {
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

type resolvingHeaderProviderFixture struct {
	canonicalArtistProviderFixture
	source   persistence.AutomaticFallbackProviderSource
	resolves int
}

func (provider *resolvingHeaderProviderFixture) ResolveCurrentMusicBrainzSource(context.Context) (persistence.AutomaticFallbackProviderSource, error) {
	provider.resolves++
	return provider.source, nil
}

type retryHeaderAdmissionFixture struct {
	matchingAcquisitionRepositoryFixture
	admit func(uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, []persistence.MatchingProviderRequest) error
}

func (repository *retryHeaderAdmissionFixture) AdvanceMatchingAcquisitionForDelivery(ctx context.Context, river persistence.RiverInserter, runID uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim, revision int64, phase persistence.MatchingAcquisitionPhase, children []persistence.MatchingProviderRequest) (bool, error) {
	if err := repository.admit(runID, attempt, jobID, claim, revision, children); err != nil {
		return false, err
	}
	return repository.matchingAcquisitionRepositoryFixture.AdvanceMatchingAcquisitionForDelivery(ctx, river, runID, attempt, jobID, claim, revision, phase, children)
}

func TestCanonicalArtistHeaderWaveRetriesWithNewlyUsableCard(t *testing.T) {
	artist := uuid.NewString()
	source := persistence.AutomaticFallbackProviderSource{ID: uuid.New(), ProviderID: uuid.New(), ConfigurationIdentity: "config", Endpoint: "https://example.com"}
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}
	artistRef := persistence.MatchingCanonicalEntityRef{Kind: "artist", MBID: artist, ContentRevision: 3}
	catalog := persistence.ArtistDiscographySnapshot{Key: persistence.ArtistDiscographyKey{
		ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, ArtistMBID: artist,
	}, ContentRevision: 7, LastVerifiedAt: time.Now()}
	provider := &resolvingHeaderProviderFixture{source: source}
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		catalog.ReleaseKeys = append(catalog.ReleaseKeys, id)
		catalog.ReleaseHints = append(catalog.ReleaseHints, persistence.ArtistDiscographyReleaseHint{ReleaseID: id})
		provider.data.Missing = append(provider.data.Missing, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
	}
	provider.data.Discographies = []persistence.ArtistDiscographySnapshot{catalog}
	provider.data.Entities = []persistence.MatchingCanonicalEntity{{Ref: artistRef}}
	provider.data.Dependencies = persistence.MatchingCanonicalDependencies{
		SchemaVersion: 1, Scope: scope, Entities: []persistence.MatchingCanonicalEntityRef{artistRef},
		Discographies: []persistence.MatchingCanonicalDiscographyRef{{ArtistMBID: artist, ContentRevision: catalog.ContentRevision}},
	}
	repository := &retryHeaderAdmissionFixture{}
	requestID, runID := uuid.New(), uuid.New()
	cacheKey := "artist-discography:" + artist
	payload, _ := json.Marshal(catalog)
	cursor, _ := json.Marshal(map[string]any{"canonical_mode": "canonical_artist_v1", "artist_mbid": artist, "artist_ref": artistRef, "next_offset": 0, "next_request_id": requestID, "next_cache_key": cacheKey})
	repository.snapshot = persistence.MatchingAcquisitionSnapshot{
		Revision: 4, Phase: persistence.MatchingAcquisitionArtistCatalogPage, Intent: persistence.MatchingAcquisitionIntent{SchemaVersion: 2},
		Input: json.RawMessage(fmt.Sprintf(`{"artist_mbid":%q,"offset":0,"limit":100}`, artist)), Output: cursor,
	}
	repository.acceptArtistResponse(requestID, "provider_artist_release_browse", cacheKey, payload)

	claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 5, RiverAttempt: 2}
	admissions := 0
	seen := make(map[uuid.UUID]bool)
	repository.admit = func(gotRun uuid.UUID, attempt int, jobID int64, gotClaim persistence.MatchingDeliveryClaim, revision int64, children []persistence.MatchingProviderRequest) error {
		if gotRun != runID || attempt != 1 || jobID != 17 || gotClaim != claim || revision != 4 {
			t.Fatalf("admission %d did not use the original delivery fence", admissions)
		}
		if admissions >= 2 || len(children) != len(catalog.ReleaseKeys)-admissions {
			t.Fatalf("admission %d received %d children", admissions, len(children))
		}
		for i, child := range children {
			op := child.Operation
			id := catalog.ReleaseKeys[i+admissions]
			var intent providerFetchIntent
			if op == nil || op.ID == uuid.Nil || seen[op.ID] || op.Kind != "provider_release_lookup" || op.State != "queued" ||
				op.ProviderCacheKey == nil || *op.ProviderCacheKey != "release-lookup:"+id || op.ProviderExplicitRefresh ||
				op.ProviderSourceID == nil || *op.ProviderSourceID != source.ID || op.ProviderID == nil || *op.ProviderID != source.ProviderID ||
				op.ProviderConfigurationIdentity == nil || *op.ProviderConfigurationIdentity != source.ConfigurationIdentity || op.ProviderEndpoint != source.Endpoint ||
				json.Unmarshal(op.InputSnapshot, &intent) != nil || intent != (providerFetchIntent{SchemaVersion: 1, MBID: id}) ||
				child.Args != (ProviderFetchOperationArgs{OperationID: op.ID}) {
				t.Fatalf("admission %d received invalid child for %s: %+v", admissions, id, child)
			}
			seen[op.ID] = true
		}
		admissions++
		if admissions == 1 {
			// A sibling's accepted lookup made the first card usable just before admission.
			ref := persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: catalog.ReleaseKeys[0], ContentRevision: 1}
			provider.data.Missing = provider.data.Missing[1:]
			provider.data.Entities = append(provider.data.Entities, persistence.MatchingCanonicalEntity{Ref: ref})
			provider.data.Dependencies.Entities = append(provider.data.Dependencies.Entities, ref)
			return persistence.ErrMatchingArtistHeaderInputsChanged
		}
		return nil
	}
	acquisition := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	changed, acquired, err := acquisition.AdvanceDelivery(t.Context(), runID, 1, 17, claim, 0)
	if !changed || !acquired || err != nil {
		t.Fatalf("advance = (%t, %t, %v)", changed, acquired, err)
	}
	if admissions != 2 || provider.resolves != 2 || len(provider.prepared) != 0 ||
		len(repository.phases) != 1 || len(repository.parked) != 0 || repository.snapshot.Revision != 5 {
		t.Fatalf("admissions=%d resolves=%d individually prepared=%d committed=%d parked=%d revision=%d",
			admissions, provider.resolves, len(provider.prepared), len(repository.phases), len(repository.parked), repository.snapshot.Revision)
	}
}
