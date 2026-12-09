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

// TestMatchingAcquisitionFencesFailedProviderDependency verifies that a saved
// snapshot whose registered provider child settled with a terminal failure is
// fenced before any provider cache read, child preparation, or acquisition
// advance. The failed dependency must never be read as a successful step.
func TestMatchingAcquisitionFencesFailedProviderDependency(t *testing.T) {
	requestID := uuid.New()
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{
		Revision: 1, Phase: "admitted", FailedProviderRequestID: &requestID,
	}}
	provider := &matchingAcquisitionProviderFixture{responses: map[string][]byte{}}
	acquisition := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})

	changed, acquired, err := acquisition.Advance(context.Background(), uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1})
	if changed || !acquired || !errors.Is(err, ErrMatchingAcquisitionProviderFailed) {
		t.Fatalf("failed dependency: changed=%t acquired=%t err=%v, want provider-failed sentinel", changed, acquired, err)
	}
	var failure MatchingAcquisitionDependencyFailure
	if !errors.As(err, &failure) || failure.RequestID != requestID {
		t.Fatalf("failed dependency: cause=%v err=%v, want request %s", failure.RequestID, err, requestID)
	}
	if len(repository.phases) != 0 || len(repository.children) != 0 || len(repository.parked) != 0 || len(provider.prepared) != 0 {
		t.Fatalf("failed dependency performed provider work: phases=%d children=%d parked=%d prepared=%d, want none",
			len(repository.phases), len(repository.children), len(repository.parked), len(provider.prepared))
	}
}

// Malformed and legacy page-shaped payloads cannot serve as compound receipts.
func TestMatchingAcquisitionClassifiesMalformedCatalogPageSentinel(t *testing.T) {
	artistID := "11111111-1111-4111-8111-111111111111"
	duplicateID := "22222222-2222-4222-8222-222222222222"
	cases := []struct {
		name    string
		payload string
	}{
		{name: "missing envelope keys", payload: `{"releases":[]}`},
		{name: "legacy empty page", payload: `{"release-count":0,"release-offset":0,"releases":[]}`},
		{name: "legacy duplicate release id", payload: `{"release-count":2,"release-offset":0,"releases":[{"id":"` + duplicateID + `"},{"id":"` + duplicateID + `"}]}`},
		{name: "legacy invalid release id", payload: `{"release-count":1,"release-offset":0,"releases":[{"id":"not-a-uuid"}]}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repository, provider := matchingAcquisitionFailureCatalogFixture(artistID, nil, []byte(testCase.payload))
			acquisition := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
			changed, acquired, err := acquisition.Advance(context.Background(), uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1})
			if changed || !acquired || !errors.Is(err, ErrInvalidMatchingAcquisitionResponse) {
				t.Fatalf("malformed catalog page: changed=%t acquired=%t err=%v, want invalid-response sentinel", changed, acquired, err)
			}
		})
	}
}

func TestMatchingAcquisitionIncompleteLegacyCatalogRequiresReplan(t *testing.T) {
	artistID := "11111111-1111-4111-8111-111111111111"
	repository, provider := matchingAcquisitionFailureCatalogFixture(artistID, nil, nil)
	var output map[string]any
	if err := json.Unmarshal(repository.snapshot.Output, &output); err != nil {
		t.Fatal(err)
	}
	output["next_cache_key"] = "artist-release-browse:" + artistID + ":0:100"
	repository.snapshot.Output, _ = json.Marshal(output)
	service := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	changed, acquired, err := service.Advance(context.Background(), uuid.New(), 1, 1, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1})
	if changed || !acquired || !errors.Is(err, ErrMatchingAcquisitionReceiptMissing) || len(provider.prepared) != 0 {
		t.Fatalf("legacy cursor: changed=%t acquired=%t err=%v prepared=%d", changed, acquired, err, len(provider.prepared))
	}
}

// matchingAcquisitionFailureCatalogFixture builds a saved artist_catalog_page
// cursor whose cached browse page is the supplied raw payload, so a single
// advance reads and classifies exactly that page.
func matchingAcquisitionFailureCatalogFixture(artistID string, catalogCount *int, payload []byte) (*matchingAcquisitionRepositoryFixture, *matchingAcquisitionProviderFixture) {
	cacheKey := "artist-discography:" + artistID
	output := map[string]any{
		"artist_mbid":     artistID,
		"next_offset":     0,
		"complete":        false,
		"next_request_id": uuid.New(),
		"next_cache_key":  cacheKey,
	}
	if catalogCount != nil {
		output["catalog_count"] = *catalogCount
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		panic(err)
	}
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{
		Revision: 1,
		Phase:    persistence.MatchingAcquisitionArtistCatalogPage,
		Input:    json.RawMessage(fmt.Sprintf(`{"artist_mbid":%q,"offset":0,"limit":%d}`, artistID, matchingCatalogPageSize)),
		Output:   encoded,
	}}
	provider := &matchingAcquisitionProviderFixture{responses: map[string][]byte{cacheKey: payload}}
	repository.acceptArtistResponse(output["next_request_id"].(uuid.UUID), "provider_artist_release_browse", cacheKey, payload)
	return repository, provider
}
