package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type matchingAcquisitionRepositoryFixture struct {
	snapshot        persistence.MatchingAcquisitionSnapshot
	phases          []persistence.MatchingAcquisitionPhase
	children        []int
	parked          []persistence.MatchingAcquisitionPhase
	artistResponses map[uuid.UUID]*persistence.MatchingArtistResponse
}

func (repository *matchingAcquisitionRepositoryFixture) GetMatchingArtistResponse(_ context.Context, _ uuid.UUID, requestID uuid.UUID) (*persistence.MatchingArtistResponse, error) {
	return repository.artistResponses[requestID], nil
}

// acceptArtistResponse registers the immutable accepted response named by a
// durable request identity. Tests seed it from the phase output that requested
// the child, never from a later provider cache read.
func (repository *matchingAcquisitionRepositoryFixture) acceptArtistResponse(requestID uuid.UUID, kind, cacheKey string, payload []byte) {
	if repository.artistResponses == nil {
		repository.artistResponses = make(map[uuid.UUID]*persistence.MatchingArtistResponse)
	}
	repository.artistResponses[requestID] = &persistence.MatchingArtistResponse{Kind: kind, CacheKey: cacheKey, Payload: payload}
}

func acceptArtistResponseForLatestPhase(t *testing.T, repository *matchingAcquisitionRepositoryFixture, provider *matchingAcquisitionProviderFixture, kind string) {
	t.Helper()
	if len(repository.phases) == 0 {
		t.Fatal("no acquisition phase recorded to accept a provider response for")
	}
	var output struct {
		RequestID uuid.UUID `json:"next_request_id"`
		CacheKey  string    `json:"next_cache_key"`
	}
	if err := json.Unmarshal(repository.phases[len(repository.phases)-1].Output, &output); err != nil {
		t.Fatalf("decode acquisition phase output: %v", err)
	}
	if output.RequestID == uuid.Nil || output.CacheKey == "" {
		t.Fatalf("acquisition phase output has no next provider child: %s", repository.phases[len(repository.phases)-1].Output)
	}
	payload, ok := provider.responses[output.CacheKey]
	if !ok {
		t.Fatalf("no fixture response for %s", output.CacheKey)
	}
	repository.acceptArtistResponse(output.RequestID, kind, output.CacheKey, payload)
}

func (repository *matchingAcquisitionRepositoryFixture) GetMatchingAcquisitionMetadataCapture(context.Context, uuid.UUID, string) ([]persistence.MatchingAcquisitionCapturedMember, string, bool, error) {
	return []persistence.MatchingAcquisitionCapturedMember{{MemberID: uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), Tags: json.RawMessage(`{"ALBUMARTIST":["Fixture Artist"]}`)}}, "fixture-capture-digest", true, nil
}

func (repository *matchingAcquisitionRepositoryFixture) ParkMatchingAcquisitionForDelivery(_ context.Context, _ uuid.UUID, _ int, _ int64, _ persistence.MatchingDeliveryClaim, _ int64, phase persistence.MatchingAcquisitionPhase) (bool, error) {
	repository.parked = append(repository.parked, phase)
	return true, nil
}

func (repository *matchingAcquisitionRepositoryFixture) GetMatchingAcquisition(context.Context, uuid.UUID) (persistence.MatchingAcquisitionSnapshot, bool, error) {
	return repository.snapshot, true, nil
}

func (repository *matchingAcquisitionRepositoryFixture) AdvanceMatchingAcquisitionForDelivery(_ context.Context, _ persistence.RiverInserter, _ uuid.UUID, _ int, _ int64, _ persistence.MatchingDeliveryClaim, _ int64, phase persistence.MatchingAcquisitionPhase, children []persistence.MatchingProviderRequest) (bool, error) {
	repository.phases = append(repository.phases, phase)
	repository.children = append(repository.children, len(children))
	repository.snapshot.Revision, repository.snapshot.Phase = phase.Revision, phase.Phase
	repository.snapshot.Input, repository.snapshot.Output = phase.Input, phase.Output
	return true, nil
}

type matchingAcquisitionProviderFixture struct {
	responses map[string][]byte
	prepared  []persistence.Operation
}

func (provider *matchingAcquisitionProviderFixture) CachedResponse(_ context.Context, key string) (*persistence.ProviderCachedResponse, error) {
	payload, exists := provider.responses[key]
	if !exists {
		return nil, fmt.Errorf("no fixture response for %s", key)
	}
	return &persistence.ProviderCachedResponse{Payload: payload}, nil
}

func (provider *matchingAcquisitionProviderFixture) PrepareOperation(_ context.Context, kind, artist string, offset, limit int, _ bool) (*persistence.Operation, error) {
	key := fmt.Sprintf("artist-release-browse:%s:%d:%d", artist, offset, limit)
	discography := kind == "artist_discography"
	if discography {
		key = "artist-discography:" + artist
		kind = "artist_release_browse"
	}
	operation := persistence.Operation{
		ID: uuid.New(), Kind: "provider_" + kind, State: "queued", ProviderCacheKey: &key,
		InputSnapshot: json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q,"offset":%d,"limit":%d,"discography":%t}`, artist, offset, limit, discography)),
	}
	provider.prepared = append(provider.prepared, operation)
	return &provider.prepared[len(provider.prepared)-1], nil
}

type matchingAcquisitionRiverFixture struct{}

func (matchingAcquisitionRiverFixture) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, nil
}

func TestAcceptedArtistResponseRequiresOwnedReceipt(t *testing.T) {
	runID, requestID := uuid.New(), uuid.New()
	key := "artist-search:0:100:artist"
	repository := &matchingAcquisitionRepositoryFixture{}
	provider := &matchingAcquisitionProviderFixture{responses: map[string][]byte{key: []byte(`{"artists":[]}`)}}
	service := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	legacy := persistence.MatchingAcquisitionIntent{SchemaVersion: 1}
	if _, err := service.acceptedArtistResponse(context.Background(), legacy, runID, requestID, "provider_artist_search", key); err == nil {
		t.Fatal("legacy acquisition used an unowned cache response")
	}
	intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2}
	repository.acceptArtistResponse(uuid.New(), "provider_artist_search", key, provider.responses[key])
	if _, err := service.acceptedArtistResponse(context.Background(), intent, runID, requestID, "provider_artist_search", key); err == nil {
		t.Fatal("another request's receipt satisfied the requested response")
	}
	repository.acceptArtistResponse(requestID, "provider_artist_search", key, provider.responses[key])
	service = NewMatchingAcquisitionService(repository, &matchingAcquisitionProviderFixture{}, matchingAcquisitionRiverFixture{})
	if _, err := service.acceptedArtistResponse(context.Background(), intent, runID, requestID, "provider_artist_search", key); err != nil {
		t.Fatalf("owned receipt unavailable after restart: %v", err)
	}
}

func matchingDiscographyFixture(t *testing.T, artistID string, releases []string) []byte {
	t.Helper()
	hints := make([]persistence.ArtistDiscographyReleaseHint, 0, len(releases))
	for _, id := range releases {
		hints = append(hints, persistence.ArtistDiscographyReleaseHint{ReleaseID: id})
	}
	payload, err := json.Marshal(persistence.ArtistDiscographySnapshot{
		Key:         persistence.ArtistDiscographyKey{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config", ArtistMBID: artistID},
		ReleaseKeys: releases, ReleaseHints: hints, ContentRevision: 1, LastVerifiedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestMatchingAcquisitionAcceptsCompoundCatalogToCatalogReady(t *testing.T) {
	artistID := "11111111-1111-4111-8111-111111111111"
	initialKey := "artist-search:0:100:artist"
	intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2, InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{{
		OperationID: uuid.New(), Kind: "provider_artist_search", CacheKey: initialKey,
		Input: json.RawMessage(`{"schema_version":1,"query":"artist","offset":0,"limit":100}`),
	}}}
	provider := &matchingAcquisitionProviderFixture{responses: map[string][]byte{
		initialKey: []byte(`{"artists":[{"id":"` + artistID + `","name":"Fixture Artist"}],"count":1,"offset":0}`),
	}}
	releases := make([]string, 201)
	for i := range releases {
		releases[i] = uuid.NewString()
	}
	provider.responses["artist-discography:"+artistID] = matchingDiscographyFixture(t, artistID, releases)
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{
		Intent: intent, Phase: "admitted", Input: json.RawMessage(`{"intent_digest":"test"}`), Output: json.RawMessage(`{"state":"admitted"}`),
	}}
	repository.acceptArtistResponse(intent.InitialProviderInputs[0].OperationID, "provider_artist_search", initialKey, provider.responses[initialKey])
	service := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	runID := uuid.New()
	claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}
	for step := 0; step < 2; step++ {
		changed, acquired, err := service.Advance(context.Background(), runID, 1, int64(step+1), claim)
		if err != nil || !acquired || !changed {
			t.Fatalf("advance step %d: changed=%t acquired=%t err=%v", step, changed, acquired, err)
		}
		if step == 0 {
			acceptArtistResponseForLatestPhase(t, repository, provider, "provider_artist_release_browse")
		}
		// The service is reconstructed between deliveries to model process restart.
		service = NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	}
	if repository.snapshot.Phase != "catalog_ready" || repository.snapshot.Revision != 2 {
		t.Fatalf("terminal acquisition phase/revision=%q/%d, want catalog_ready/2", repository.snapshot.Phase, repository.snapshot.Revision)
	}
	if fmt.Sprint(repository.children) != "[1 0]" {
		t.Fatalf("children per phase=%v, want [1 0]", repository.children)
	}
	var output struct {
		CatalogCount    int      `json:"catalog_count"`
		CoveredReleases int      `json:"covered_releases"`
		ReleaseIDs      []string `json:"release_ids"`
		Complete        bool     `json:"complete"`
	}
	if err := json.Unmarshal(repository.snapshot.Output, &output); err != nil {
		t.Fatal(err)
	}
	if !output.Complete || output.CatalogCount != 201 || output.CoveredReleases != 201 || len(output.ReleaseIDs) != 201 {
		t.Fatalf("catalog manifest=%+v, want complete coverage of all 201 releases", output)
	}
}

// matchingAcquisitionCatalogFixture builds an admitted snapshot plus a provider
// whose initial artist search is valid, and returns the browse cache key that
// the first advance will request.
func matchingAcquisitionCatalogFixture(artistID string, browsePayload []byte) (*matchingAcquisitionRepositoryFixture, *matchingAcquisitionProviderFixture, string) {
	initialKey := "artist-search:0:100:artist"
	searchID := uuid.New()
	intent := persistence.MatchingAcquisitionIntent{SchemaVersion: 2, InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{{
		OperationID: searchID, Kind: "provider_artist_search", CacheKey: initialKey,
		Input: json.RawMessage(`{"schema_version":1,"query":"artist","offset":0,"limit":100}`),
	}}}
	browseKey := "artist-discography:" + artistID
	provider := &matchingAcquisitionProviderFixture{responses: map[string][]byte{
		initialKey: []byte(`{"artists":[{"id":"` + artistID + `","name":"Fixture Artist"}],"count":1,"offset":0}`),
		browseKey:  browsePayload,
	}}
	repository := &matchingAcquisitionRepositoryFixture{snapshot: persistence.MatchingAcquisitionSnapshot{
		Intent: intent, Phase: "admitted", Input: json.RawMessage(`{"intent_digest":"test"}`), Output: json.RawMessage(`{"state":"admitted"}`),
	}}
	repository.acceptArtistResponse(searchID, "provider_artist_search", initialKey, provider.responses[initialKey])
	return repository, provider, browseKey
}

func TestMatchingAcquisitionRejectsMalformedCatalogEnvelope(t *testing.T) {
	artistID := "11111111-1111-4111-8111-111111111111"
	releaseID := uuid.NewString()
	cases := []struct {
		name    string
		payload string
	}{
		{name: "search shaped envelope", payload: `{"count":1,"offset":0,"releases":[{"id":"` + releaseID + `"}]}`},
		{name: "missing release-count", payload: `{"release-offset":0,"releases":[]}`},
		{name: "null release-offset", payload: `{"release-count":1,"release-offset":null,"releases":[]}`},
		{name: "negative release-count", payload: `{"release-count":-1,"release-offset":0,"releases":[]}`},
		{name: "missing releases", payload: `{"release-count":1,"release-offset":0}`},
		{name: "null releases", payload: `{"release-count":1,"release-offset":0,"releases":null}`},
		{name: "page overruns count", payload: `{"release-count":0,"release-offset":0,"releases":[{"id":"` + releaseID + `"}]}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repository, provider, _ := matchingAcquisitionCatalogFixture(artistID, []byte(testCase.payload))
			service := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
			runID := uuid.New()
			claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}
			if _, acquired, err := service.Advance(context.Background(), runID, 1, 1, claim); err != nil || !acquired {
				t.Fatalf("start artist browse: acquired=%t err=%v", acquired, err)
			}
			acceptArtistResponseForLatestPhase(t, repository, provider, "provider_artist_release_browse")
			service = NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
			changed, acquired, err := service.Advance(context.Background(), runID, 1, 2, claim)
			if err == nil || !acquired || changed {
				t.Fatalf("malformed catalog envelope: changed=%t acquired=%t err=%v, want rejection", changed, acquired, err)
			}
		})
	}
}

func TestMatchingAcquisitionAcceptsEmptyCatalog(t *testing.T) {
	artistID := "11111111-1111-4111-8111-111111111111"
	repository, provider, _ := matchingAcquisitionCatalogFixture(artistID, matchingDiscographyFixture(t, artistID, []string{}))
	service := NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	runID := uuid.New()
	claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}
	for step := 0; step < 2; step++ {
		changed, acquired, err := service.Advance(context.Background(), runID, 1, int64(step+1), claim)
		if err != nil || !acquired || !changed {
			t.Fatalf("advance step %d: changed=%t acquired=%t err=%v", step, changed, acquired, err)
		}
		if step == 0 {
			acceptArtistResponseForLatestPhase(t, repository, provider, "provider_artist_release_browse")
		}
		service = NewMatchingAcquisitionService(repository, provider, matchingAcquisitionRiverFixture{})
	}
	if repository.snapshot.Phase != "catalog_ready" {
		t.Fatalf("empty catalog phase=%q, want catalog_ready", repository.snapshot.Phase)
	}
	if fmt.Sprint(repository.children) != "[1 0]" {
		t.Fatalf("children per page=%v, want [1 0]", repository.children)
	}
	var output struct {
		CatalogCount    int      `json:"catalog_count"`
		CoveredReleases int      `json:"covered_releases"`
		ReleaseIDs      []string `json:"release_ids"`
		Complete        bool     `json:"complete"`
	}
	if err := json.Unmarshal(repository.snapshot.Output, &output); err != nil {
		t.Fatal(err)
	}
	if !output.Complete || output.CatalogCount != 0 || output.CoveredReleases != 0 || len(output.ReleaseIDs) != 0 {
		t.Fatalf("empty catalog manifest=%+v, want complete zero coverage", output)
	}
}
