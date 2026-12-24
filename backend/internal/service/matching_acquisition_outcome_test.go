package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMatchingAcquisitionParksAcceptedEmptyArtistSearch(t *testing.T) {
	searchID := uuid.New()
	const cacheKey = "artist-search:0:100:unknown"
	intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2, InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{{
		OperationID: searchID, Kind: "provider_artist_search", CacheKey: cacheKey,
		Input: json.RawMessage(`{"schema_version":1,"query":"unknown","offset":0,"limit":100}`),
	}}}
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{Intent: intent, Revision: 0, Phase: "admitted", Output: json.RawMessage(`{"canonical_mode":"canonical_artist_v1"}`)}}
	provider := &matchingAcquisitionProviderFixture{}
	runID := uuid.New()
	claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}
	payload := []byte(`{"artists":[],"count":0,"offset":0}`)
	repository.acceptArtistResponse(uuid.New(), "provider_artist_search", cacheKey, payload)
	acquisition := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	if _, _, err := acquisition.AdvanceDelivery(t.Context(), runID, 1, 3, claim, 0); !errors.Is(err, ErrMatchingAcquisitionReceiptMissing) {
		t.Fatalf("another request's receipt satisfied the requested response: %v", err)
	}
	repository.acceptArtistResponse(searchID, "provider_artist_search", cacheKey, payload)
	acquisition = NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	changed, acquired, err := acquisition.AdvanceDelivery(t.Context(), runID, 1, 3, claim, 0)
	if err != nil || !changed || !acquired {
		t.Fatalf("advance: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	if len(repository.parked) != 1 || len(repository.phases) != 0 || len(provider.prepared) != 0 {
		t.Fatalf("parked=%d advanced=%d child requests=%d; expected policy wait without provider calls", len(repository.parked), len(repository.phases), len(provider.prepared))
	}
	if repository.parked[0].Phase != "waiting_policy" || len(repository.parked[0].ResponseProvenance) == 0 {
		t.Fatalf("parked phase=%+v; expected waiting_policy with accepted-response provenance", repository.parked[0])
	}
}

func TestMatchingAcquisitionClassifiesMalformedAcceptedSearch(t *testing.T) {
	const cacheKey = "artist-search:0:100:malformed"
	searchID := uuid.New()
	intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2, InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{{
		OperationID: searchID, Kind: "provider_artist_search", CacheKey: cacheKey,
		Input: json.RawMessage(`{"schema_version":1,"query":"malformed","offset":0,"limit":100}`),
	}}}
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{Intent: intent, Phase: "admitted", Output: json.RawMessage(`{"canonical_mode":"canonical_artist_v1"}`)}}
	provider := &matchingAcquisitionProviderFixture{}
	acquisition := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	for _, payload := range []string{
		`{"artists":[`,
		`{"artists":[]}`,
		`{"artists":[],"count":1,"offset":0}`,
		`{"artists":[],"count":0,"offset":100}`,
	} {
		repository.acceptArtistResponse(searchID, "provider_artist_search", cacheKey, []byte(payload))
		_, _, err := acquisition.AdvanceDelivery(context.Background(), uuid.New(), 1, 3, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}, 0)
		if !errors.Is(err, ErrInvalidMatchingAcquisitionResponse) || len(repository.parked) != 0 || len(provider.prepared) != 0 {
			t.Fatalf("malformed page %q must fail without parking or another search: %v", payload, err)
		}
	}
}

func TestMatchingAcquisitionRejectsUnmarkedArtistAdmission(t *testing.T) {
	const key = "artist-search:0:100:artist"
	id := uuid.New()
	intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2, InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{{OperationID: id, Kind: "provider_artist_search", CacheKey: key, Input: json.RawMessage(`{"schema_version":1,"query":"artist","offset":0,"limit":100}`)}}}
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{Intent: intent, Phase: "admitted"}}
	provider := &matchingAcquisitionProviderFixture{}
	repository.acceptArtistResponse(id, "provider_artist_search", key, []byte(`{"artists":[{"id":"11111111-1111-4111-8111-111111111111","name":"Artist"}]}`))
	acquisition := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	changed, _, err := acquisition.AdvanceDelivery(context.Background(), uuid.New(), 1, 3, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}, 0)
	if err == nil || changed || len(repository.phases) != 0 || len(repository.parked) != 0 || len(provider.prepared) != 0 {
		t.Fatalf("unmarked admission advanced: changed=%v err=%v", changed, err)
	}
}
