package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type canonicalFallbackReviewFixture struct {
	data     persistence.MatchingCanonicalData
	graphErr error
	dataErr  error
}

func (f canonicalFallbackReviewFixture) ReadCanonicalMatchingData(context.Context, persistence.MatchingCanonicalScope, []persistence.MatchingCanonicalKey, []string) (persistence.MatchingCanonicalData, error) {
	return f.data, f.dataErr
}

func (f canonicalFallbackReviewFixture) GetCanonicalMusicBrainzMatchingSnapshot(context.Context, string, string, []string, []string) (persistence.ProviderMatchingSnapshot, error) {
	return persistence.ProviderMatchingSnapshot{}, f.graphErr
}

func TestCanonicalFallbackReviewExhaustionAndMissingStage(t *testing.T) {
	run, group, source, provider := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	analysis := uuid.New()
	capture := persistence.IncomingGroupingCapture{
		VariantID: uuid.New(), WorkID: uuid.New(), LocationID: uuid.New(), RootID: uuid.New(),
		CaptureAnalysisID: &analysis, Ready: true, RelativePath: "one.flac",
		ConfiguredPath: "/music", InventoryPath: "/music", Tags: json.RawMessage(`{"ALBUM":["Alpha"]}`),
	}
	location := persistence.IncomingGroupingMemberLocation{
		VariantID: capture.VariantID, WorkID: capture.WorkID, RootID: capture.RootID, LocationID: capture.LocationID,
		RelativePath: capture.RelativePath, ConfiguredPath: capture.ConfiguredPath, InventoryPath: capture.InventoryPath,
	}
	target, err := json.Marshal(map[string]any{
		"schema_version": 1, "grouping_revision": 0, "pair_threshold": "0.5", "policy_version": MatchingLayoutPolicyVersion,
		"captures": []any{map[string]any{"location_id": capture.LocationID, "tag_encoding": nil}},
		"target": map[string]any{"schema_version": 2, "group_id": group, "group_revision": "revision",
			"members": []any{map[string]any{"variant_id": capture.VariantID, "ready": true,
				"locations": []any{location}, "captures": []any{capture}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "config"}
	deps := persistence.MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{}}
	sourceFence := persistence.MatchingFallbackProviderSource{ID: source, ProviderID: provider, Endpoint: "endpoint", ConfigurationIdentity: "config"}
	intent := persistence.MatchingAcquisitionIntent{LayoutTarget: target, FallbackProviderSource: &sourceFence,
		FallbackQueryPlan: json.RawMessage(`{"schema_version":1,"stages":[{"kind":"album","query":"release:Alpha","offset":0,"limit":10}]}`)}
	fence := persistence.MatchingRunFenceSnapshot{GroupID: group}
	payload := json.RawMessage(`{"count":0,"offset":0,"releases":[]}`)
	canonical, _ := canonicalFallbackJSON(payload)
	sum := sha256.Sum256(canonical)
	search := persistence.MatchingFallbackSearchReceipt{RunID: run, RequestID: uuid.New(), ProviderSourceID: source,
		ConfigurationIdentity: "config", CacheKey: "search", Payload: payload, PayloadDigestVersion: 2, PayloadSHA256: hex.EncodeToString(sum[:])}
	universe, err := persistence.MatchingFallbackUniverseFromReceipt("provider_release_search", search)
	if err != nil {
		t.Fatal(err)
	}
	stage := persistence.MatchingFallbackCalculationContext{RunID: run, AcquisitionRevision: 1, Intent: intent, Target: fence,
		RunSourceID: source, RunProviderID: provider, RunEndpoint: "endpoint", RunConfiguration: "config",
		SearchReceipt: search, SearchKind: "provider_release_search", SearchCacheKey: "search", CanonicalUniverse: &universe}
	digest, err := persistence.MatchingFallbackCalculationInputDigest(stage)
	if err != nil {
		t.Fatal(err)
	}
	seal := persistence.MatchingFallbackSealAuthority{RunID: run, Intent: intent, Target: fence, SourceID: source, ProviderID: provider,
		Endpoint: "endpoint", SourceConfiguration: "config", RunProviderConfiguration: "config", CanonicalDependencies: &deps,
		ProofHistory: []persistence.MatchingFallbackSealCalculationReference{{AcquisitionRevision: 1, SchemaVersion: 1, InputDigest: digest}}}
	reader := canonicalFallbackReviewFixture{data: persistence.MatchingCanonicalData{Dependencies: deps}}
	result, ok, err := calculateCanonicalFallbackReview(context.Background(), seal, []persistence.MatchingFallbackCalculationContext{stage}, reader, 0.5)
	if err != nil || !ok || result.Decision.Status != persistence.MatchingLayoutDecisionNone || len(result.Stages) != 1 {
		t.Fatalf("exhausted result = %+v, %v, %v", result, ok, err)
	}
	dataFailure := errors.New("header read failed")
	reader.dataErr = dataFailure
	if _, ok, err := calculateCanonicalFallbackReview(context.Background(), seal, []persistence.MatchingFallbackCalculationContext{stage}, reader, 0.5); ok || !errors.Is(err, dataFailure) {
		t.Fatalf("header read failure: %v, %v", ok, err)
	}
	reader.dataErr = nil
	seal.Intent.FallbackQueryPlan = json.RawMessage(`{"schema_version":1,"stages":[{"kind":"album","query":"release:Alpha","offset":0,"limit":10},{"kind":"track","query":"recording:One","offset":0,"limit":10}]}`)
	stage.Intent = seal.Intent
	digest, _ = persistence.MatchingFallbackCalculationInputDigest(stage)
	seal.ProofHistory[0].InputDigest = digest
	if _, ok, err := calculateCanonicalFallbackReview(context.Background(), seal, []persistence.MatchingFallbackCalculationContext{stage}, reader, 0.5); err != nil || ok {
		t.Fatalf("unexecuted later stage accepted: %v, %v", ok, err)
	}
	seal.ProofHistory[0].InputDigest = "tampered"
	if _, ok, err := calculateCanonicalFallbackReview(context.Background(), seal, []persistence.MatchingFallbackCalculationContext{stage}, reader, 0.5); err != nil || ok {
		t.Fatalf("changed historical context accepted: %v, %v", ok, err)
	}
	// A newly ranked edition without its current scoring graph cannot prove a
	// negative, even when the historical search receipt is complete.
	id := "00000000-0000-4000-8000-000000000001"
	search.Payload = json.RawMessage(`{"count":1,"offset":0,"releases":[{"id":"00000000-0000-4000-8000-000000000001","score":93}]}`)
	canonical, _ = canonicalFallbackJSON(search.Payload)
	sum = sha256.Sum256(canonical)
	search.PayloadSHA256 = hex.EncodeToString(sum[:])
	universe, err = persistence.MatchingFallbackUniverseFromReceipt("provider_release_search", search)
	if err != nil {
		t.Fatal(err)
	}
	stage.SearchReceipt, stage.CanonicalUniverse = search, &universe
	ref := persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: id, ContentRevision: 1}
	reader.data.Entities = []persistence.MatchingCanonicalEntity{{Ref: ref, Fields: json.RawMessage(`{"title":"Alpha"}`)}}
	reader.data.Dependencies.Entities = []persistence.MatchingCanonicalEntityRef{ref}
	digest, _ = persistence.MatchingFallbackCalculationInputDigest(stage)
	seal.ProofHistory[0].InputDigest = digest
	if _, ok, err := calculateCanonicalFallbackReview(context.Background(), seal, []persistence.MatchingFallbackCalculationContext{stage}, reader, 0.5); err != nil || ok {
		t.Fatalf("missing scoring graph accepted: %v, %v", ok, err)
	}
	reader.graphErr = fmt.Errorf("lookup: %w", persistence.ErrMatchingCanonicalGraphUnavailable)
	if _, ok, err := calculateCanonicalFallbackReview(context.Background(), seal, []persistence.MatchingFallbackCalculationContext{stage}, reader, 0.5); err != nil || ok {
		t.Fatalf("unavailable graph: %v, %v", ok, err)
	}
	failure := errors.New("database down")
	reader.graphErr = failure
	if _, ok, err := calculateCanonicalFallbackReview(context.Background(), seal, []persistence.MatchingFallbackCalculationContext{stage}, reader, 0.5); ok || !errors.Is(err, failure) {
		t.Fatalf("graph read failure: %v, %v", ok, err)
	}
}

func TestCanonicalFallbackReviewDependencyRace(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	id := uuid.NewString()
	left := persistence.MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope,
		Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: id, ContentRevision: 1}},
		Discographies: []persistence.MatchingCanonicalDiscographyRef{}}
	right := left
	right.Entities = []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: id, ContentRevision: 2}}
	if _, ok, err := mergeCanonicalFallbackReviewDependencies(left, right); ok || !errors.Is(err, errCanonicalReviewRetry) {
		t.Fatalf("conflicting revisions: ok=%v err=%v", ok, err)
	}
	right.Entities = nil
	if _, ok, err := mergeCanonicalFallbackReviewDependencies(left, right); ok || err != nil {
		t.Fatalf("invalid graph: ok=%v err=%v", ok, err)
	}
}

func TestCanonicalFallbackReviewEvaluationIncludesFullInventory(t *testing.T) {
	group, member, work, source, provider := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	analysis := uuid.New()
	tags := json.RawMessage(`{"TITLE":["Song"]}`)
	capture := persistence.IncomingGroupingCapture{WorkID: work, VariantID: member, CaptureAnalysisID: &analysis, Tags: tags, Ready: true}
	frozen := fallbackCapture{SchemaVersion: 2, GroupID: group, GroupRevision: "revision", Members: []fallbackCaptureMember{{
		VariantID: member, Ready: true, Captures: []persistence.IncomingGroupingCapture{capture},
	}}}
	target, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	target, _ = canonicalFallbackJSON(target)
	sum := sha256.Sum256(target)
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "config"}
	id1, id2 := uuid.NewString(), uuid.NewString()
	ref1 := persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: id1, ContentRevision: 1}
	ref2 := persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: id2, ContentRevision: 1}
	deps := persistence.MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{ref1}, Discographies: []persistence.MatchingCanonicalDiscographyRef{}}
	fullDeps := deps
	fullDeps.Entities = []persistence.MatchingCanonicalEntityRef{ref1, ref2}
	seal := persistence.MatchingFallbackSealAuthority{RunID: uuid.New(), SourceID: source, ProviderID: provider,
		Endpoint: "endpoint", SourceConfiguration: "config", Digest: "digest",
		Target:           persistence.MatchingRunFenceSnapshot{GroupID: group, GroupRevision: "revision", Capture: target, CaptureDigest: hex.EncodeToString(sum[:])},
		CapturedMetadata: []persistence.MatchingAcquisitionCapturedMember{{MemberID: member, WorkID: work, CaptureAnalysisID: &analysis, Tags: tags}}}
	track := uuid.New()
	graph := persistence.ProviderMatchingSnapshot{Source: persistence.ProviderSource{ID: source, ProviderID: provider,
		Endpoint: "endpoint", Namespace: "musicbrainz", ConfigurationIdentity: "config"},
		AcceptedProjectionRevision: "projection", CanonicalDependencies: &fullDeps,
		Releases: []persistence.MatchingRelease{
			{ID: uuid.New(), ProviderKey: id1, Complete: true},
			{ID: uuid.New(), ProviderKey: id2, Complete: true, Tracks: []persistence.MatchingReleaseTrack{{ID: track, Medium: 0, Position: 0, TrackTitle: "Song"}}},
		}}
	result := canonicalFallbackReviewResult{Dependencies: deps, Decision: persistence.MatchingLayoutDecision{Status: persistence.MatchingLayoutDecisionNone}}
	evaluation, ok := canonicalFallbackReviewEvaluation(context.Background(), seal, result, graph, "search", []string{id1, id2})
	if !ok {
		t.Fatal("complete graph was rejected")
	}
	var envelope struct {
		Proposal reviewProposal  `json:"review_proposal"`
		Decision json.RawMessage `json:"evaluation_decision"`
	}
	if err := json.Unmarshal(evaluation.Groups[0].Evidence, &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Decision) != 0 || len(envelope.Proposal.Releases) != 2 || len(envelope.Proposal.Files) != 1 ||
		len(evaluation.Groups[0].CanonicalDependencies.Entities) != 2 {
		t.Fatalf("unexpected review-only evidence: %+v", envelope)
	}
	foundTrack := false
	for _, release := range envelope.Proposal.Releases {
		for _, position := range release.Positions {
			if position.TrackID == track && position.Medium == 0 && position.Position == 0 {
				foundTrack = true
			}
		}
	}
	if !foundTrack {
		t.Fatal("unranked release track was not retained at its zero-based position")
	}
	graph.CanonicalDependencies = &deps
	if _, ok := canonicalFallbackReviewEvaluation(context.Background(), seal, result, graph, "search", []string{id1, id2}); ok {
		t.Fatal("missing full-inventory dependency accepted")
	}
	fullDeps.Entities[0].ContentRevision++
	graph.CanonicalDependencies = &fullDeps
	if _, ok := canonicalFallbackReviewEvaluation(context.Background(), seal, result, graph, "search", []string{id1, id2}); ok {
		t.Fatal("conflicting scoring and review graph revisions accepted")
	}
}
