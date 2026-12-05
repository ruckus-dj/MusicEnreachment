package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type canonicalFallbackAdmissionFixture struct {
	*matchingAcquisitionRepositoryFixture
	receipt  persistence.MatchingFallbackSearchReceipt
	output   persistence.MatchingFallbackCanonicalStageOutput
	universe persistence.MatchingFallbackUniverse
	children []persistence.MatchingProviderRequest
}

func (fixture *canonicalFallbackAdmissionFixture) GetMatchingFallbackSearchReceipt(context.Context, uuid.UUID, uuid.UUID) (*persistence.MatchingFallbackSearchReceipt, error) {
	return &fixture.receipt, nil
}

func (fixture *canonicalFallbackAdmissionFixture) AdvanceCanonicalFallbackSearchForDelivery(
	_ context.Context, _ persistence.RiverInserter, _ uuid.UUID, _ int, _ int64, _ persistence.MatchingDeliveryClaim,
	_ int64, _ persistence.MatchingFallbackSearchProof, output persistence.MatchingFallbackCanonicalStageOutput,
	universe persistence.MatchingFallbackUniverse, children []persistence.MatchingProviderRequest,
) (bool, error) {
	fixture.output, fixture.universe, fixture.children = output, universe, children
	return true, nil
}

type canonicalFallbackProvider struct{}

func (canonicalFallbackProvider) PrepareOperation(_ context.Context, kind, id string, offset, limit int, refresh bool) (*persistence.Operation, error) {
	if kind != "release_lookup" || offset != 0 || limit != 0 || refresh {
		return nil, fmt.Errorf("unexpected operation")
	}
	key := "release-lookup:" + id
	return &persistence.Operation{ID: uuid.New(), ProviderCacheKey: &key}, nil
}

func TestCanonicalFallbackSearchRegistersCompleteUniverse(t *testing.T) {
	runID, requestID := uuid.New(), uuid.New()
	releases := make([]map[string]string, 12)
	for i := range releases {
		releases[i] = map[string]string{"id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), "title": "not authoritative"}
	}
	payload, _ := json.Marshal(map[string]any{"count": 1, "offset": 0, "recordings": []any{
		map[string]any{"id": "00000000-0000-4000-8000-000000000100", "score": 91, "releases": releases},
	}})
	canonical, err := canonicalFallbackJSON(payload)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	fixture := &canonicalFallbackAdmissionFixture{
		matchingAcquisitionRepositoryFixture: &matchingAcquisitionRepositoryFixture{},
		receipt: persistence.MatchingFallbackSearchReceipt{
			RunID: runID, RequestID: requestID, Payload: payload, PayloadDigestVersion: 2, PayloadSHA256: hex.EncodeToString(digest[:]),
		},
	}
	snapshot := persistence.MatchingAcquisitionSnapshot{
		Revision: 4, Output: json.RawMessage(`{"canonical_mode":"canonical_fallback_v1"}`),
		Intent: persistence.MatchingAcquisitionIntent{
			InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{{OperationID: requestID}},
			FallbackQueryPlan:     json.RawMessage(`{"stages":[{"kind":"track","query":"x","offset":0,"limit":10}]}`),
		},
	}
	acquisition := NewMatchingAcquisitionService(fixture, canonicalFallbackProvider{}, matchingAcquisitionRiverFixture{})
	changed, handled, err := acquisition.advanceFallbackSearch(context.Background(), snapshot, runID, 1, 1, persistence.MatchingDeliveryClaim{})
	if err != nil || !changed || !handled {
		t.Fatalf("advance = %v, %v, %v", changed, handled, err)
	}
	if len(fixture.children) != 12 || len(fixture.output.Lookups) != 12 || fixture.output.CanonicalMode != persistence.MatchingCanonicalFallbackMode ||
		fixture.output.OriginHydrationRevision != 5 {
		t.Fatalf("unexpected handoff: %+v", fixture.output)
	}
	for i, id := range fixture.universe.ReleaseIDs {
		if fixture.output.Lookups[i].ReleaseID != id || *fixture.children[i].Operation.ProviderCacheKey != "release-lookup:"+id {
			t.Fatalf("lookup %d does not match universe", i)
		}
	}
}
