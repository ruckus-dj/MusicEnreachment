package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type canonicalFallbackCalculationFixture struct {
	*matchingAcquisitionRepositoryFixture
	stage    persistence.MatchingFallbackCalculationContext
	recorded bool
	ranked   []string
	digest   string
}

func (fixture *canonicalFallbackCalculationFixture) GetMatchingFallbackCalculationReceipt(context.Context, uuid.UUID, int64) (*persistence.MatchingFallbackCalculationReceipt, error) {
	return nil, nil
}
func (fixture *canonicalFallbackCalculationFixture) LoadMatchingFallbackCalculationContext(context.Context, uuid.UUID, int64) (persistence.MatchingFallbackCalculationContext, bool, error) {
	return fixture.stage, true, nil
}
func (fixture *canonicalFallbackCalculationFixture) RecordMatchingFallbackCalculationForDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, string, persistence.MatchingLayoutDecision) (bool, error) {
	panic("legacy recorder must not be used")
}
func (fixture *canonicalFallbackCalculationFixture) RecordCanonicalMatchingFallbackCalculationForDelivery(_ context.Context, _ uuid.UUID, _ int, _ int64, _ persistence.MatchingDeliveryClaim, _ int64, digest string, ranked []string, _ persistence.MatchingLayoutDecision) (bool, error) {
	fixture.recorded, fixture.ranked, fixture.digest = true, ranked, digest
	return false, nil
}

func TestCanonicalFallbackApplicabilityUsesCanonicalRecorder(t *testing.T) {
	runID, groupID, sourceID, providerID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	analysis := uuid.New()
	capture := persistence.IncomingGroupingCapture{
		VariantID: uuid.New(), WorkID: uuid.New(), LocationID: uuid.New(), RootID: uuid.New(),
		CaptureAnalysisID: &analysis, Ready: true, RelativePath: "one.flac",
		ConfiguredPath: "/music", InventoryPath: "/music", Tags: json.RawMessage(`{"ALBUM":["Alpha"],"TITLE":["One"]}`),
	}
	location := persistence.IncomingGroupingMemberLocation{
		VariantID: capture.VariantID, WorkID: capture.WorkID, RootID: capture.RootID, LocationID: capture.LocationID,
		RelativePath: capture.RelativePath, ConfiguredPath: capture.ConfiguredPath, InventoryPath: capture.InventoryPath,
	}
	target, err := json.Marshal(map[string]any{
		"schema_version": 1, "grouping_revision": 0, "pair_threshold": "0.5", "policy_version": MatchingLayoutPolicyVersion,
		"captures": []any{map[string]any{"location_id": capture.LocationID, "tag_encoding": nil}},
		"target": map[string]any{"schema_version": 2, "group_id": groupID, "group_revision": "revision",
			"members": []any{map[string]any{"variant_id": capture.VariantID, "ready": true,
				"locations": []any{location}, "captures": []any{capture}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	releaseID := "00000000-0000-4000-8000-000000000001"
	payload := json.RawMessage(`{"count":1,"offset":0,"releases":[{"id":"00000000-0000-4000-8000-000000000001","title":"wrong search title","score":93}]}`)
	canonical, err := canonicalFallbackJSON(payload)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(canonical)
	search := persistence.MatchingFallbackSearchReceipt{
		RunID: runID, RequestID: uuid.New(), ProviderSourceID: sourceID, ConfigurationIdentity: "config",
		CacheKey: "search", RequestInput: json.RawMessage(`{}`), Payload: payload,
		PayloadDigestVersion: 2, PayloadSHA256: hex.EncodeToString(sum[:]),
	}
	universe, err := persistence.MatchingFallbackUniverseFromReceipt("provider_release_search", search)
	if err != nil {
		t.Fatal(err)
	}
	scope := persistence.MatchingFallbackProviderSource{ID: sourceID, ProviderID: providerID, Endpoint: "endpoint", ConfigurationIdentity: "config"}
	ref := persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: releaseID, ContentRevision: 4}
	data := persistence.MatchingCanonicalData{Entities: []persistence.MatchingCanonicalEntity{{Ref: ref, Fields: json.RawMessage(`{"title":"Alpha"}`)}}, Dependencies: persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
		Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: sourceID, ConfigurationIdentity: "config"},
		Entities:      []persistence.MatchingCanonicalEntityRef{ref}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}}
	lookupID := uuid.New()
	cacheKey := "release-lookup:" + releaseID
	lookupInput := json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q}`, releaseID))
	lookupPayload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Alpha"}`, releaseID))
	lookupSource := persistence.ProviderSource{ID: sourceID, ProviderID: providerID, Namespace: "musicbrainz", Endpoint: scope.Endpoint, ConfigurationIdentity: scope.ConfigurationIdentity}
	projection := persistence.ProviderMatchingSnapshot{
		Source: lookupSource, Releases: []persistence.MatchingRelease{{ID: uuid.New(), ProviderKey: releaseID, Name: "Alpha"}},
		Responses: map[string]*persistence.ProviderCachedResponse{
			cacheKey: {ProviderSourceID: sourceID, ProviderID: providerID, CacheKey: cacheKey, Payload: lookupPayload},
		},
		AcceptedProjectionRevision: strings.Repeat("a", 64),
	}
	projectionJSON, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	hashJSON := func(value json.RawMessage) string {
		t.Helper()
		canonical, err := canonicalFallbackJSON(value)
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(canonical)
		return hex.EncodeToString(hash[:])
	}
	lookup := persistence.MatchingFallbackCalculationLookupAuthority{
		RequestID: lookupID, ReleaseID: releaseID, Kind: "provider_release_lookup", ProviderSourceID: sourceID,
		ProviderID: providerID, Endpoint: scope.Endpoint, Configuration: scope.ConfigurationIdentity, CacheKey: cacheKey, Input: lookupInput,
	}
	lookupReceipt := persistence.MatchingFallbackLookupReceipt{
		RunID: runID, RequestID: lookupID, ProviderSourceID: sourceID, ConfigurationIdentity: scope.ConfigurationIdentity,
		CacheKey: cacheKey, RequestInput: lookupInput, Payload: lookupPayload, PayloadSHA256: hashJSON(lookupPayload),
		AcceptedProjection: projectionJSON, ProjectionSHA256: hashJSON(projectionJSON),
	}
	phaseInput, err := json.Marshal(map[string]any{
		"stage_index": 0, "search_request_id": search.RequestID, "origin_hydration_revision": 6,
		"release_ids": universe.ReleaseIDs, "search_manifest": universe,
	})
	if err != nil {
		t.Fatal(err)
	}
	phaseOutput, err := json.Marshal(persistence.MatchingFallbackCanonicalStageOutput{
		CanonicalMode: persistence.MatchingCanonicalFallbackMode, SearchRequestID: search.RequestID,
		OriginHydrationRevision: 6, Lookups: []persistence.MatchingFallbackCanonicalLookup{{ReleaseID: releaseID, RequestID: lookupID, CacheKey: cacheKey}},
	})
	if err != nil {
		t.Fatal(err)
	}
	provenance, err := json.Marshal([]any{map[string]any{"request_id": search.RequestID, "cache_key": search.CacheKey, "payload_sha256": search.PayloadSHA256}})
	if err != nil {
		t.Fatal(err)
	}
	stage := persistence.MatchingFallbackCalculationContext{
		RunID: runID, AcquisitionRevision: 7, SearchKind: "provider_release_search", SearchReceipt: search,
		SearchCacheKey: search.CacheKey, SearchInput: search.RequestInput,
		CanonicalUniverse: &universe, CanonicalData: &data,
		PhaseInput: phaseInput, PhaseOutput: phaseOutput, PhaseProvenance: provenance,
		Lookups: []persistence.MatchingFallbackCalculationLookupAuthority{lookup}, LookupReceipts: []persistence.MatchingFallbackLookupReceipt{lookupReceipt},
		RunSourceID: sourceID, RunProviderID: providerID, RunEndpoint: scope.Endpoint, RunConfiguration: scope.ConfigurationIdentity,
		Target: persistence.MatchingRunFenceSnapshot{Version: 2, GroupID: groupID, GroupRevision: "revision", CaptureDigest: "digest"},
		Intent: persistence.MatchingAcquisitionIntent{SchemaVersion: 3, FenceVersion: 2, FallbackProviderSource: &scope,
			Targets: []persistence.MatchingTarget{{GroupID: groupID, Revision: "revision"}}, TargetCaptureDigest: "digest", LayoutTarget: target},
	}
	fixture := &canonicalFallbackCalculationFixture{matchingAcquisitionRepositoryFixture: &matchingAcquisitionRepositoryFixture{}, stage: stage}
	acquisition := NewMatchingAcquisitionService(fixture, canonicalFallbackProvider{}, matchingAcquisitionRiverFixture{})
	changed, handled, err := acquisition.advanceFallbackApplicability(context.Background(), persistence.MatchingAcquisitionSnapshot{Revision: 7}, runID, 1, 1, persistence.MatchingDeliveryClaim{})
	if err != nil || changed || !handled || !fixture.recorded || len(fixture.ranked) != 1 || fixture.ranked[0] != releaseID {
		t.Fatalf("advance = %v, %v, %v; recorded=%v ranked=%v", changed, handled, err, fixture.recorded, fixture.ranked)
	}
	digest, err := persistence.MatchingFallbackCalculationInputDigest(stage)
	if err != nil || fixture.digest != digest {
		t.Fatalf("base digest = %q, want %q (%v)", fixture.digest, digest, err)
	}
	fixture.recorded = false
	fixture.stage.LookupReceipts = nil
	if _, _, err := acquisition.advanceFallbackApplicability(context.Background(), persistence.MatchingAcquisitionSnapshot{Revision: 7}, runID, 1, 1, persistence.MatchingDeliveryClaim{}); err == nil || fixture.recorded {
		t.Fatal("missing selected lookup reached the recorder")
	}
	fixture.recorded = false
	fixture.stage = stage
	fixture.stage.CanonicalData = nil
	if _, _, err := acquisition.advanceFallbackApplicability(context.Background(), persistence.MatchingAcquisitionSnapshot{Revision: 7}, runID, 1, 1, persistence.MatchingDeliveryClaim{}); err == nil || fixture.recorded {
		t.Fatal("incomplete canonical evidence reached the recorder")
	}
}

func TestCanonicalFallbackExhaustionDoesNotRehydrateReviewKeys(t *testing.T) {
	runID := uuid.New()
	contextJSON, err := json.Marshal(persistence.MatchingFallbackCalculationContext{
		CanonicalUniverse: &persistence.MatchingFallbackUniverse{Version: persistence.MatchingFallbackUniverseVersion},
		CanonicalData:     &persistence.MatchingCanonicalData{},
		AcceptedShortlist: persistence.MatchingAcceptedShortlist{ReleaseIDs: []string{"00000000-0000-4000-8000-000000000001"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := persistence.MatchingAcquisitionSnapshot{
		Revision: 12, Phase: persistence.MatchingAcquisitionFallbackApplicability,
		Intent: persistence.MatchingAcquisitionIntent{FallbackQueryPlan: json.RawMessage(`{"stages":[{"kind":"track","query":"x","offset":0,"limit":10}]}`)},
	}
	fixture := &fallbackAdvancementRepository{
		matchingAcquisitionRepositoryFixture: &matchingAcquisitionRepositoryFixture{snapshot: snapshot},
		receipt: &persistence.MatchingFallbackCalculationReceipt{
			RunID: runID, AcquisitionRevision: 12, StageIndex: 0, Context: contextJSON,
			LayoutDecision: persistence.MatchingLayoutDecision{Status: persistence.MatchingLayoutDecisionNone},
		},
	}
	provider := &fallbackAdvancementProvider{}
	acquisition := NewMatchingAcquisitionService(fixture, provider, matchingAcquisitionRiverFixture{})
	changed, handled, err := acquisition.advanceFallbackApplicability(context.Background(), snapshot, runID, 1, 1, persistence.MatchingDeliveryClaim{})
	if err != nil || !changed || !handled || provider.prepared != 0 {
		t.Fatalf("advance = %v, %v, %v; prepared=%d", changed, handled, err, provider.prepared)
	}
}
