//go:build integration

package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// This drives a real version-2 automatic run through durable provider and
// matching deliveries against a local MusicBrainz-compatible HTTP server.
func TestMatchingAcquisitionV2SealedWorkerPublishesPostgreSQL(t *testing.T) {
	runMatchingAcquisitionV2SealedWorker(t, false)
}

func TestMatchingArtistReviewRefreshUsesOwnedDiscoveryPostgreSQL(t *testing.T) {
	runMatchingAcquisitionV2SealedWorker(t, true)
}

func runMatchingAcquisitionV2SealedWorker(t *testing.T, refreshOnly bool) {
	t.Parallel()
	fixture := newAnalysisDispatchFixtureWithMetadata(t)
	database := fixture.database
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const artistID = "33333333-3333-4333-8333-333333333333"
	const editionMBID = "00000001-4444-4444-8444-000000000001"
	var requestMu sync.Mutex
	var artistSearches int
	var browseOffsets []int
	var artistSearchEmpty atomic.Bool
	var providerRequests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/artist/"+artistID:
			_, _ = w.Write([]byte(`{"id":"` + artistID + `","name":"Fixture Artist","sort-name":"Fixture Artist","genres":[]}`))
		case strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/artist" && r.URL.Query().Get("query") == "artist:Fixture Artist":
			requestMu.Lock()
			artistSearches++
			requestMu.Unlock()
			if artistSearchEmpty.Load() {
				_, _ = w.Write([]byte(`{"count":0,"offset":0,"created":"2026-01-02T00:00:00Z","artists":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"count":1,"offset":0,"created":"2026-01-01T00:00:00Z","artists":[{"id":"` + artistID + `","name":"Fixture Artist","disambiguation":"fixture","unknown_artist_field":"preserve-artist-search"}]}`))
		case strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/release" && r.URL.Query().Get("artist") == artistID:
			offset := 0
			if _, err := fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &offset); err != nil {
				t.Errorf("parse artist browse offset %q: %v", r.URL.Query().Get("offset"), err)
			}
			limit := 0
			if _, err := fmt.Sscanf(r.URL.Query().Get("limit"), "%d", &limit); err != nil {
				t.Errorf("parse artist browse limit %q: %v", r.URL.Query().Get("limit"), err)
			}
			requestMu.Lock()
			browseOffsets = append(browseOffsets, offset)
			requestMu.Unlock()
			if limit != 100 || offset != 0 && offset != 100 {
				t.Errorf("artist browse requested offset=%d limit=%d; want offset 0 or 100 with limit 100", offset, limit)
			}
			count := 101
			start, end := offset+1, offset+100
			if offset == 100 {
				count, start, end = 101, 101, 101
			}
			var releases strings.Builder
			for index := start; index <= end; index++ {
				if index > start {
					releases.WriteByte(',')
				}
				releaseID := fmt.Sprintf("%08x-4444-4444-8444-%012x", index, index)
				fmt.Fprintf(&releases, `{"id":%q,"title":"Fixture Release %03d","date":"2001","disambiguation":"sparse catalog entry","unknown_release_field":"preserve-release-%03d"}`, releaseID, index, index)
			}
			_, _ = fmt.Fprintf(w, `{"release-count":%d,"release-offset":%d,"releases":[%s],"unknown_browse_field":"preserve-artist-release-browse-%d"}`, count, offset, releases.String(), offset)
		case strings.HasPrefix(strings.TrimSuffix(r.URL.Path, "/"), "/ws/2/release/"):
			releaseID := strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/"), "/ws/2/release/")
			if releaseID != editionMBID {
				const unrelatedArtistID = "77777777-7777-4777-8777-777777777777"
				_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Unrelated Release","artist-credit":[{"name":"Unrelated Artist","artist":{"id":%q,"name":"Unrelated Artist"}}],"media":[]}`, releaseID, unrelatedArtistID)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Fixture Album","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}],"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"55555555-5555-4555-8555-555555555555","number":"1","position":1,"title":"Fixture Track","recording":{"id":"66666666-6666-4666-8666-666666666666","title":"Fixture Track","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist","genres":[]}}]}}]}]}`, releaseID, artistID, artistID)
		default:
			t.Errorf("unexpected MusicBrainz request: %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer server.Close()

	repository := persistence.NewSetupManagerRepository(database)
	registry := settings.New(persistence.NewSettingsRepository(database), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatalf("save MusicBrainz test endpoint: %v", err)
	}
	cache := persistence.NewProviderCacheRepository(database)
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Timeout: 5 * time.Second}, nil)
	fetch := service.NewProviderFetchService(registry, factory, cache)
	operations := service.NewOperations(repository)
	providerWorker := NewProviderFetchWorker(fetch, operations)
	applyWorker := NewMatchingApplyWorker(repository, operations)
	grouping := persistence.NewIncomingGroupingRepository(database)
	groups := service.NewIncomingGroups(grouping)
	inserter := &incomingMatchingReconcileInserterSlot{}
	platform := tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}
	publications := service.NewLibraryPublications(repository, registry, inserter, platform)
	publicationAssets := service.NewPublicationAssetPreparer(repository, inserter,
		service.NewPublicationLyricsResolver(registry, nil), registry, platform, nil)
	client, listenerPool, err := PrepareWithWorkers(ctx, fixture.databaseURL, database.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &MatchingEvaluationWorker{})
		river.AddWorker(workers, applyWorker)
		river.AddWorker(workers, providerWorker)
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
		river.AddWorker(workers, &PublicationAutoAlbumWorker{})
		river.AddWorker(workers, NewAutomaticAlbumPositionWorker(publications, repository, groups))
		river.AddWorker(workers, NewAutomaticAlbumLyricsWorker(publicationAssets, repository))
		river.AddWorker(workers, &LibraryEditionArtworkWorker{})
		river.AddWorker(workers, &LibraryArtistPhotoWorker{})
		river.AddWorker(workers, &PublicationAssetWorker{})
		river.AddWorker(workers, &PublicationWorker{})
		river.AddWorker(workers, &matchingReconciliationRegistrationWorker{})
	})
	if err != nil {
		t.Fatalf("prepare River with matching and provider workers: %v", err)
	}
	t.Cleanup(listenerPool.Close)
	inserter.inserter = client
	operations = service.NewOperationsWithRiver(repository, client)
	repository.SetRiverInserter(client)
	providerWorker.operations = operations
	applyWorker.operations = operations

	// Use source-analysis output to form the real staged group, as production
	// matching does; no hand-written source rows or provider graph fixtures.
	analysis := fixture.startWithMetadata(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *analysis.RiverJobID)
	// Stop the analysis fixture's River client so it cannot claim the provider
	// and matching deliveries driven manually below. The helper is idempotent,
	// so the fixture can still stop the client and close the pool in cleanup.
	stopRiverClient(t, fixture.client)
	prepareMatchingPublicationAdmissionFixture(t, ctx, fixture)
	if err := groups.Refresh(ctx); err != nil {
		t.Fatalf("refresh groups from analyzed source: %v", err)
	}
	groupSnapshot, err := groups.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(groupSnapshot.Groups) != 1 || len(groupSnapshot.Groups[0].Members) != 1 {
		t.Fatalf("staged groups = %+v; want one ready group with one member", groupSnapshot.Groups)
	}
	group := groupSnapshot.Groups[0]
	var groupingEpoch int64
	if err := database.NewRaw(`SELECT revision FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &groupingEpoch); err != nil {
		t.Fatal(err)
	}

	// The reconciliation event is dispatched and claimed through its real
	// persistence fences before automatic admission.
	fetch = fetch.WithDurableOperations(repository, client)
	providerWorker.fetch = fetch
	inventory := persistence.NewSourceInventoryRepository(database)
	var event persistence.IncomingMatchingReconcileEvent
	if err := database.NewSelect().Model(&event).Where("reason = ?", "analysis_success").Order("created_at ASC").Order("id ASC").Limit(1).Scan(ctx); err != nil {
		t.Fatalf("read source-analysis reconciliation event: %v", err)
	}
	if err := inventory.DispatchPendingMatchingReconciliations(ctx, client); err != nil {
		t.Fatalf("dispatch source-analysis reconciliation event: %v", err)
	}
	eventPtr, err := inventory.GetIncomingMatchingReconciliationEvent(ctx, event.ID)
	if err != nil || eventPtr == nil || eventPtr.RegisteredJobID == nil {
		t.Fatalf("read dispatched reconciliation event: event=%+v err=%v", eventPtr, err)
	}
	event = *eventPtr
	eventEpoch, claimed, err := inventory.ClaimIncomingMatchingReconciliationDelivery(ctx, event.ID, *event.RegisteredJobID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim source-analysis reconciliation event: claimed=%v err=%v", claimed, err)
	}

	artistSearch, err := fetch.PrepareOperation(ctx, "artist_search", "artist:Fixture Artist", 0, 1, false)
	if err != nil {
		t.Fatalf("prepare initial artist search: %v", err)
	}
	queryDescriptor := append(json.RawMessage(nil), artistSearch.InputSnapshot...)
	parentID := uuid.New()
	parent := &persistence.Operation{ID: parentID, Kind: (service.MatchingEvaluationOperationArgs{}).Kind(), State: "queued", Stage: "waiting_provider", Attempt: 1}
	providerID, sourceID := *artistSearch.ProviderID, *artistSearch.ProviderSourceID
	artistSearch.ProviderID = &providerID
	artistSearch.ProviderSourceID = &sourceID
	admitted, err := repository.AdmitAutomaticArtistMatchingRun(ctx, client, persistence.AutomaticArtistMatchingAdmission{
		Parent: parent, ParentArgs: persistence.MatchingEvaluationWakeArgs{OperationID: parentID},
		Provider: persistence.MatchingProviderRequest{Operation: artistSearch, Args: service.ProviderFetchOperationArgs{OperationID: artistSearch.ID}},
		GroupID:  group.ID, ExpectedGroupRevision: group.Revision, GroupingEpoch: groupingEpoch,
		PolicyVersion: service.MatchingPolicyVersion, ArtistQueryPlanVersion: 1, QueryDescriptor: queryDescriptor,
		EventID: event.ID, EventRiverJobID: *event.RegisteredJobID, EventRiverAttempt: 1, EventDeliveryEpoch: eventEpoch,
	})
	if err != nil {
		t.Fatalf("admit automatic version-2 matching run: %v", err)
	}
	if admitted.AlreadyAdmitted || admitted.Operation == nil || admitted.Operation.RiverJobID == nil || artistSearch.RiverJobID == nil {
		t.Fatalf("automatic matching admission did not persist initial deliveries: %+v", admitted)
	}
	parentID = admitted.OriginalRunID
	var persistedParentInput struct {
		SchemaVersion int `json:"schema_version"`
		Plan          struct {
			SchemaVersion int    `json:"schema_version"`
			Intent        string `json:"intent"`
			Mode          string `json:"mode"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(admitted.Operation.InputSnapshot, &persistedParentInput); err != nil || persistedParentInput.SchemaVersion != 1 ||
		persistedParentInput.Plan.SchemaVersion != 4 || persistedParentInput.Plan.Intent != "automatic_artist_acquisition" || persistedParentInput.Plan.Mode != "automatic" {
		t.Fatalf("admitted parent routing snapshot=%s err=%v; want repository-generated plan-4 envelope", admitted.Operation.InputSnapshot, err)
	}
	var admissionCaptureDigest []byte
	if err := database.NewRaw(`SELECT target_capture_digest FROM matching_run_target WHERE run_id=?`, parentID).Scan(ctx, &admissionCaptureDigest); err != nil || len(admissionCaptureDigest) == 0 {
		t.Fatalf("read admitted target capture digest: digest=%x err=%v", admissionCaptureDigest, err)
	}
	if _, err := database.NewRaw(`UPDATE incoming_grouping_state SET revision=revision+1,needs_refresh=false WHERE singleton=true`).Exec(ctx); err != nil {
		t.Fatalf("advance unrelated grouping epoch after admission: %v", err)
	}

	evaluator := service.NewMatchingEvaluationService(groups, grouping, cache,
		persistence.NewIncomingMatchCandidateRepository(database), registry)
	acquisition := service.NewMatchingAcquisitionService(repository, fetch, client)
	matchingWorker := NewMatchingEvaluationWorker(repository, evaluator, operations).WithAcquisition(acquisition)

	runMatchingDelivery := func(jobID int64) {
		t.Helper()
		job, err := client.JobGet(ctx, jobID)
		if err != nil || job.Queue != persistence.MatchingLocalQueue {
			t.Fatalf("matching River job = %+v, %v; want queue %q", job, err, persistence.MatchingLocalQueue)
		}
		setMatchingRiverJobRunning(t, ctx, database, jobID)
		if err := matchingWorker.Work(ctx, &river.Job[service.MatchingEvaluationOperationArgs]{
			JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1},
			Args:   service.MatchingEvaluationOperationArgs{OperationID: parentID},
		}); err != nil {
			t.Fatalf("run matching delivery %d: %v", jobID, err)
		}
	}
	runProviderDelivery := func(operationID uuid.UUID) *persistence.Operation {
		t.Helper()
		operation, err := repository.GetOperation(ctx, operationID)
		if err != nil {
			t.Fatal(err)
		}
		if operation.RiverJobID == nil {
			t.Fatalf("provider operation %s has no River delivery", operationID)
		}
		if err := providerWorker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: &rivertype.JobRow{ID: *operation.RiverJobID, Attempt: operation.Attempt},
			Args:   service.ProviderFetchOperationArgs{OperationID: operationID},
		}); err != nil {
			t.Fatalf("run provider delivery %s: %v", operationID, err)
		}
		completed, err := repository.GetOperation(ctx, operationID)
		if err != nil {
			t.Fatal(err)
		}
		if completed.State != "succeeded" || completed.Stage != "provider_response_saved" {
			t.Fatalf("provider operation %s state/stage=%s/%s; want succeeded/provider_response_saved", operationID, completed.State, completed.Stage)
		}
		return completed
	}
	nextWake := func() int64 {
		t.Helper()
		var jobID int64
		if err := database.NewRaw(`SELECT river_job_id FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL ORDER BY river_job_id DESC LIMIT 1`, parentID).Scan(ctx, &jobID); err != nil {
			t.Fatalf("read pending matching wake: %v", err)
		}
		return jobID
	}
	assertParentWaiting := func(stage string) {
		t.Helper()
		operation, err := repository.GetOperation(ctx, parentID)
		if err != nil {
			t.Fatal(err)
		}
		if operation.State == "succeeded" || operation.State == "failed" || operation.Stage != stage {
			safeError := ""
			if operation.SafeError != nil {
				safeError = *operation.SafeError
			}
			t.Fatalf("parent state/stage=%s/%s safe_error=%q; want nonterminal stage %s", operation.State, operation.Stage, safeError, stage)
		}
	}

	// The first matching delivery consumes its already-pending provider wake and
	// must not begin acquisition before the artist search has been accepted.
	runMatchingDelivery(*admitted.Operation.RiverJobID)
	assertParentWaiting("waiting_provider")
	var initialConsumed bool
	if err := database.NewRaw(`SELECT consumed_at IS NOT NULL FROM matching_delivery WHERE run_id=? AND river_job_id=?`, parentID, *admitted.Operation.RiverJobID).Scan(ctx, &initialConsumed); err != nil || !initialConsumed {
		t.Fatalf("initial pending delivery consumed=%t err=%v; want consumed", initialConsumed, err)
	}
	runProviderDelivery(artistSearch.ID)
	runMatchingDelivery(nextWake())
	assertParentWaiting("waiting_provider")

	acquisitionSnapshot, exists, err := repository.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || acquisitionSnapshot.Phase != persistence.MatchingAcquisitionArtistCatalogPage {
		t.Fatalf("after artist settlement acquisition phase=%q exists=%t err=%v; want artist catalog page", acquisitionSnapshot.Phase, exists, err)
	}
	// Read the first browse child from its persisted acquisition input, not from
	// assumptions about generated IDs or in-memory service state.
	var firstBrowseID uuid.UUID
	if err := database.NewRaw(`SELECT id FROM operation WHERE kind='provider_artist_release_browse' AND id IN (SELECT request_id FROM matching_provider_dependency WHERE parent_run_id=?) ORDER BY created_at LIMIT 1`, parentID).Scan(ctx, &firstBrowseID); err != nil {
		t.Fatalf("read first browse operation: %v", err)
	}
	runProviderDelivery(firstBrowseID)
	// Simulate a worker restart after the first page fetch. The continuation must
	// come entirely from the persisted cursor and the newly registered child.
	matchingWorker = NewMatchingEvaluationWorker(repository, evaluator, operations).
		WithAcquisition(service.NewMatchingAcquisitionService(repository, fetch, client))
	runMatchingDelivery(nextWake())
	assertParentWaiting("waiting_provider")

	acquisitionSnapshot, exists, err = repository.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || acquisitionSnapshot.Phase != persistence.MatchingAcquisitionArtistCatalogPage {
		t.Fatalf("after first browse page acquisition phase=%q exists=%t err=%v", acquisitionSnapshot.Phase, exists, err)
	}
	var secondBrowseID uuid.UUID
	// No competing matching worker remains: the fixture consumer is stopped and
	// the manual delivery above commits the continuation synchronously. The
	// bounded wait is retained only as persistence synchronization safety, not
	// because another worker races this delivery to commit the continuation.
	deadline := time.NewTicker(10 * time.Millisecond)
	defer deadline.Stop()
	for {
		err := database.NewRaw(`SELECT id FROM operation WHERE kind='provider_artist_release_browse' AND id IN (SELECT request_id FROM matching_provider_dependency WHERE parent_run_id=?) AND id<>?`, parentID, firstBrowseID).Scan(ctx, &secondBrowseID)
		if err == nil {
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read second browse operation admitted by first page: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for second browse operation admitted by first page: %v", ctx.Err())
		case <-deadline.C:
		}
	}
	secondBrowse, err := repository.GetOperation(ctx, secondBrowseID)
	if err != nil {
		t.Fatal(err)
	}
	var secondIntent struct {
		Offset int `json:"offset"`
		Limit  int `json:"limit"`
	}
	if err := json.Unmarshal(secondBrowse.InputSnapshot, &secondIntent); err != nil || secondIntent.Offset != 100 || secondIntent.Limit != 100 {
		t.Fatalf("next-page browse intent=%+v err=%v; want offset 100 limit 100", secondIntent, err)
	}
	runProviderDelivery(secondBrowseID)
	runMatchingDelivery(nextWake())

	acquisitionSnapshot, exists, err = repository.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || acquisitionSnapshot.Phase != "catalog_ready" {
		t.Fatalf("final acquisition phase=%q exists=%t err=%v; want catalog_ready", acquisitionSnapshot.Phase, exists, err)
	}
	assertParentWaiting("ranking_pending")
	// The catalog completion wake is itself the durable ranking trigger. Drive it
	// through the real worker so ranking and its selected lookup children are
	// exercised before any caller-authored shortlist can be considered.
	runMatchingDelivery(nextWake())
	acquisitionSnapshot, exists, err = repository.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || acquisitionSnapshot.Phase != persistence.MatchingAcquisitionReleaseHydration {
		operation, operationErr := repository.GetOperation(ctx, parentID)
		var latestWake int64
		var safeError string
		if operation.SafeError != nil {
			safeError = *operation.SafeError
		}
		_ = database.NewRaw(`SELECT river_job_id FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL ORDER BY river_job_id DESC LIMIT 1`, parentID).Scan(ctx, &latestWake)
		t.Fatalf("after ranking acquisition phase=%q exists=%t err=%v operation=%+v safeError=%q operationErr=%v latestWake=%d", acquisitionSnapshot.Phase, exists, err, operation, safeError, operationErr, latestWake)
	}
	var rankedHydration struct {
		ReleaseIDs []string `json:"release_ids"`
	}
	if err := json.Unmarshal(acquisitionSnapshot.Input, &rankedHydration); err != nil || len(rankedHydration.ReleaseIDs) != 10 {
		t.Fatalf("ranked hydration input=%s err=%v; want ten selected catalog releases", acquisitionSnapshot.Input, err)
	}
	releaseKeys := make([]string, 101)
	for index := range releaseKeys {
		releaseKeys[index] = fmt.Sprintf("%08x-4444-4444-8444-%012x", index+1, index+1)
	}
	var capturedRunGroupingEpoch int64
	if err := database.NewRaw(`SELECT grouping_epoch FROM matching_run WHERE id=?`, parentID).Scan(ctx, &capturedRunGroupingEpoch); err != nil || capturedRunGroupingEpoch != groupingEpoch {
		t.Fatalf("version-2 run grouping epoch=%d err=%v; want admission epoch %d", capturedRunGroupingEpoch, err, groupingEpoch)
	}
	requestMu.Lock()
	gotArtistSearches := artistSearches
	gotBrowseOffsets := append([]int(nil), browseOffsets...)
	requestMu.Unlock()
	if gotArtistSearches != 1 || len(gotBrowseOffsets) != 2 || gotBrowseOffsets[0] != 0 || gotBrowseOffsets[1] != 100 {
		t.Fatalf("HTTP requests artist searches=%d browse offsets=%v; want one search and pages [0 100]", gotArtistSearches, gotBrowseOffsets)
	}
	sharedArtistResponse, err := fetch.CachedResponse(ctx, *artistSearch.ProviderCacheKey)
	if err != nil || sharedArtistResponse != nil {
		t.Fatalf("shared artist search response=%+v err=%v; want miss", sharedArtistResponse, err)
	}
	artistResponse, err := repository.GetMatchingArtistResponse(ctx, parentID, artistSearch.ID)
	if err != nil || artistResponse == nil || artistResponse.Kind != "provider_artist_search" || artistResponse.CacheKey != *artistSearch.ProviderCacheKey || !bytes.Contains(artistResponse.Payload, []byte("preserve-artist-search")) {
		t.Fatalf("accepted artist response=%+v err=%v; want retained raw response", artistResponse, err)
	}
	foreignResponse, err := repository.GetMatchingArtistResponse(ctx, uuid.New(), artistSearch.ID)
	if err != nil || foreignResponse != nil {
		t.Fatalf("foreign run artist response=%+v err=%v; want miss", foreignResponse, err)
	}
	firstBrowse, err := repository.GetOperation(ctx, firstBrowseID)
	if err != nil || firstBrowse.ProviderCacheKey == nil {
		t.Fatalf("read first browse cache identity: operation=%+v err=%v", firstBrowse, err)
	}
	firstResponse, err := repository.GetMatchingArtistResponse(ctx, parentID, firstBrowseID)
	if err != nil || firstResponse == nil || !bytes.Contains(firstResponse.Payload, []byte("preserve-artist-release-browse-0")) {
		t.Fatalf("accepted first browse response=%+v err=%v; want retained raw browse envelope", firstResponse, err)
	}
	secondResponse, err := repository.GetMatchingArtistResponse(ctx, parentID, secondBrowseID)
	if err != nil || secondResponse == nil || !bytes.Contains(secondResponse.Payload, []byte("preserve-artist-release-browse-100")) {
		t.Fatalf("accepted second browse response=%+v err=%v; want retained raw browse envelope", secondResponse, err)
	}
	configuration, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	graph, err := cache.GetMusicBrainzMatchingSnapshot(ctx, server.URL+"/ws/2", configuration.Identity, releaseKeys, nil)
	if err != nil || len(graph.Releases) != 101 {
		t.Fatalf("accepted sparse provider graph releases=%d err=%v; want 101 persisted releases", len(graph.Releases), err)
	}

	// Fetch each ranked lookup using the real provider worker. Every settlement
	// wakes the matching worker; the final wake seals the complete ranked set.
	var lookupIDs []uuid.UUID
	if err := database.NewRaw(`SELECT operation.id FROM matching_provider_dependency dependency JOIN operation ON operation.id=dependency.request_id WHERE dependency.parent_run_id=? AND operation.kind='provider_release_lookup' ORDER BY operation.id`, parentID).Scan(ctx, &lookupIDs); err != nil {
		t.Fatalf("read ranked release lookup operations: %v", err)
	}
	if len(lookupIDs) != len(rankedHydration.ReleaseIDs) {
		t.Fatalf("ranked release lookup count=%d; want %d", len(lookupIDs), len(rankedHydration.ReleaseIDs))
	}
	for _, lookupID := range lookupIDs {
		runProviderDelivery(lookupID)
		runMatchingDelivery(nextWake())
	}
	parentAfterSeal, err := repository.GetOperation(ctx, parentID)
	if err != nil || parentAfterSeal.State != "queued" || parentAfterSeal.Stage != "evaluation_queued" || parentAfterSeal.RiverJobID == nil {
		t.Fatalf("hydration did not seal and queue evaluation: operation=%+v err=%v", parentAfterSeal, err)
	}
	evaluationJobID := *parentAfterSeal.RiverJobID
	sealed, exists, err := acquisition.EvaluationSeal(ctx, parentID)
	if err != nil || !exists || sealed.SchemaVersion != 2 || len(sealed.ReleaseIDs) != len(rankedHydration.ReleaseIDs) || len(sealed.ReleaseLookupCacheKeys) != len(rankedHydration.ReleaseIDs) {
		t.Fatalf("read persisted evaluation seal: input=%+v exists=%v err=%v", sealed, exists, err)
	}
	// Advance only the shared artist's observation order after preparation but
	// before the durable publisher locks provider rows, as a sibling lookup can.
	matchingWorker.repository = observingMatchingPublisher{
		SetupManagerRepository: repository,
		beforePublish: func(evaluation persistence.IncomingMatchEvaluation) {
			t.Helper()
			result, err := database.NewRaw(`UPDATE provider_source_entity SET fetch_order=fetch_order+1
				WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, sourceID, artistID).Exec(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if changed, err := result.RowsAffected(); err != nil || changed != 1 {
				t.Fatalf("advance artist observation: affected=%d err=%v", changed, err)
			}
			keys := append(append([]string(nil), sealed.CatalogCacheKeys...), sealed.ReleaseLookupCacheKeys...)
			current, err := cache.GetMusicBrainzMatchingSnapshot(ctx, server.URL+"/ws/2", configuration.Identity, sealed.ReleaseIDs, keys)
			if err != nil || current.AcceptedProjectionRevision == evaluation.Provider.AcceptedProjectionRevision {
				t.Fatalf("expected a different raw projection revision after observing the same artist: %v", err)
			}
		},
	}
	runMatchingDelivery(evaluationJobID)
	completed, err := repository.GetOperation(ctx, parentID)
	if err != nil || completed.State != "succeeded" {
		if completed != nil && completed.SafeError != nil {
			t.Logf("matching failure: %s", *completed.SafeError)
		}
		t.Fatalf("sealed matching parent state=%v err=%v; want succeeded", completed, err)
	}
	var header *persistence.IncomingMatchEvaluationHeader
	var candidates []persistence.IncomingMatchCandidate
	header, candidates, err = persistence.NewIncomingMatchCandidateRepository(database).Get(ctx, group.ID)
	if err != nil || header == nil || header.PolicyVersion != service.MatchingPolicyVersion || header.FenceVersion != 2 ||
		header.TargetRunID != parentID || !bytes.Equal(header.TargetCaptureDigest, admissionCaptureDigest) {
		t.Fatalf("sealed matching publication header run=%s fence=%d digest=%x; want run=%s fence=2 digest=%x; candidates=%d err=%v", header.TargetRunID, header.FenceVersion, header.TargetCaptureDigest, parentID, admissionCaptureDigest, len(candidates), err)
	}
	assertLiveMatchingReview(t, ctx, database, group.ID, candidates)
	if refreshOnly {
		detector := service.NewArtistMatchingReviewRefreshDetector(repository, evaluator, repository).WithArtistRetrieval(fetch)
		settingsStore := persistence.NewSettingsRepository(database)
		for i, threshold := range []string{"0.41", "0.42", "0.42"} {
			if i == 1 {
				for _, key := range sealed.CatalogCacheKeys {
					if _, err := database.NewRaw(`INSERT INTO provider_response_cache
						(provider_source_id,provider_id,cache_key,payload,fetched_at,revision)
						VALUES (?,?,?,?::jsonb,now(),'foreign') ON CONFLICT (provider_source_id,cache_key)
						DO UPDATE SET payload=EXCLUDED.payload,fetched_at=EXCLUDED.fetched_at,revision=EXCLUDED.revision`,
						sourceID, providerID, key, `{"artists":[],"releases":[]}`).Exec(ctx); err != nil {
						t.Fatalf("seed conflicting discovery: %v", err)
					}
				}
			}
			if i == 2 {
				if _, err := database.NewRaw(`UPDATE provider_response_cache SET revision='new-lookup'
					WHERE provider_source_id=? AND cache_key=?`, sourceID, sealed.ReleaseLookupCacheKeys[0]).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var discoveryRows int
			if err := database.NewRaw(`SELECT count(*) FROM provider_response_cache
				WHERE provider_source_id=? AND cache_key IN (?)`, sourceID, bun.List(sealed.CatalogCacheKeys)).Scan(ctx, &discoveryRows); err != nil {
				t.Fatal(err)
			}
			if (i == 0 && discoveryRows != 0) || (i == 1 && discoveryRows != len(sealed.CatalogCacheKeys)) {
				t.Fatalf("refresh %d discovery rows = %d", i, discoveryRows)
			}
			if err := settingsStore.Set(ctx, settings.MatchingPairThresholdKey, threshold); err != nil {
				t.Fatal(err)
			}
			var before string
			var beforeWrites int
			var beforeCacheGeneration int64
			if err := database.NewRaw(`SELECT evaluation_revision FROM incoming_match_evaluation WHERE group_id=?`, group.ID).Scan(ctx, &before); err != nil {
				t.Fatal(err)
			}
			if err := database.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event`).Scan(ctx, &beforeWrites); err != nil {
				t.Fatal(err)
			}
			if err := database.NewRaw(`SELECT COALESCE(sum(generation),0) FROM provider_response_cache WHERE provider_source_id=?`, sourceID).Scan(ctx, &beforeCacheGeneration); err != nil {
				t.Fatal(err)
			}
			requests := providerRequests.Load()
			if err := detector.Refresh(ctx); err != nil {
				t.Fatalf("refresh %d: %v", i, err)
			}
			var after struct {
				Revision string `bun:"evaluation_revision"`
				Fences   []byte `bun:"provider_fences"`
			}
			if err := database.NewRaw(`SELECT evaluation_revision,provider_fences FROM incoming_match_evaluation WHERE group_id=?`, group.ID).Scan(ctx, &after); err != nil {
				t.Fatal(err)
			}
			if after.Revision == before {
				t.Fatalf("refresh %d did not publish a new review", i)
			}
			var fence persistence.IncomingMatchProviderFence
			if err := json.Unmarshal(after.Fences, &fence); err != nil {
				t.Fatal(err)
			}
			if len(fence.CacheRevisions) != len(sealed.ReleaseLookupCacheKeys) {
				t.Fatalf("refresh %d fenced discovery: %+v", i, fence.CacheRevisions)
			}
			for _, key := range sealed.ReleaseLookupCacheKeys {
				if _, ok := fence.CacheRevisions[key]; !ok {
					t.Fatalf("refresh %d missing lookup %s", i, key)
				}
			}
			var afterWrites int
			var afterCacheGeneration int64
			if err := database.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event`).Scan(ctx, &afterWrites); err != nil {
				t.Fatal(err)
			}
			if err := database.NewRaw(`SELECT COALESCE(sum(generation),0) FROM provider_response_cache WHERE provider_source_id=?`, sourceID).Scan(ctx, &afterCacheGeneration); err != nil {
				t.Fatal(err)
			}
			if providerRequests.Load() != requests || afterWrites != beforeWrites || afterCacheGeneration != beforeCacheGeneration {
				t.Fatalf("refresh %d performed provider requests or reconciliation writes", i)
			}
		}
		// Model an already-published legacy refresh with a different shortlist
		// whose own live dependencies are unchanged. Detection must still
		// restore the immutable sealed scope rather than skipping it.
		legacyIDs := sealed.ReleaseIDs[:1]
		legacyKeys := sealed.ReleaseLookupCacheKeys[:1]
		legacySnapshot, err := cache.GetMusicBrainzMatchingSnapshot(ctx, server.URL+"/ws/2", configuration.Identity, legacyIDs, legacyKeys)
		if err != nil || legacySnapshot.Responses[legacyKeys[0]] == nil {
			t.Fatalf("read legacy lookup snapshot: %v", err)
		}
		var legacy struct {
			Revision string `bun:"evaluation_revision"`
			Fences   []byte `bun:"provider_fences"`
		}
		if err := database.NewRaw(`SELECT evaluation_revision,provider_fences FROM incoming_match_evaluation WHERE group_id=?`, group.ID).Scan(ctx, &legacy); err != nil {
			t.Fatal(err)
		}
		var oldFence persistence.IncomingMatchProviderFence
		if err := json.Unmarshal(legacy.Fences, &oldFence); err != nil {
			t.Fatal(err)
		}
		oldFence.ReleaseKeys = legacyIDs
		oldFence.CacheKey = legacyKeys[0]
		oldFence.CacheRevision = legacySnapshot.Responses[legacyKeys[0]].Revision
		oldFence.CacheRevisions = map[string]*string{legacyKeys[0]: oldFence.CacheRevision}
		oldFence.AcceptedProjectionRevision = legacySnapshot.AcceptedProjectionRevision
		fenceBytes, err := json.Marshal(oldFence)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.NewRaw(`UPDATE incoming_match_evaluation SET provider_fences=?::jsonb WHERE group_id=?`, string(fenceBytes), group.ID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		requests := providerRequests.Load()
		staleRevision := uuid.NewString()
		var intercepted bool
		staleStore := reviewRefreshPublisherInterceptor{SetupManagerRepository: repository, beforePublish: func() {
			intercepted = true
			if _, err := database.NewRaw(`UPDATE incoming_match_evaluation SET evaluation_revision=? WHERE group_id=?`, staleRevision, group.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}}
		staleDetector := service.NewArtistMatchingReviewRefreshDetector(staleStore, evaluator, repository)
		if err := staleDetector.Refresh(ctx); err != nil {
			t.Fatalf("stale refresh should be ignored: %v", err)
		}
		var stale struct {
			Revision string `bun:"evaluation_revision"`
			Fences   []byte `bun:"provider_fences"`
		}
		if err := database.NewRaw(`SELECT evaluation_revision,provider_fences FROM incoming_match_evaluation WHERE group_id=?`, group.ID).Scan(ctx, &stale); err != nil {
			t.Fatal(err)
		}
		var staleFence persistence.IncomingMatchProviderFence
		if err := json.Unmarshal(stale.Fences, &staleFence); err != nil {
			t.Fatal(err)
		}
		if !intercepted || stale.Revision != staleRevision || !slices.Equal(staleFence.ReleaseKeys, legacyIDs) {
			t.Fatalf("stale repair replaced the current review: intercepted=%v revision=%s fence=%+v", intercepted, stale.Revision, staleFence)
		}
		legacy.Revision = staleRevision
		if err := detector.Refresh(ctx); err != nil {
			t.Fatalf("repair legacy review: %v", err)
		}
		var repaired struct {
			Revision string `bun:"evaluation_revision"`
			Fences   []byte `bun:"provider_fences"`
		}
		if err := database.NewRaw(`SELECT evaluation_revision,provider_fences FROM incoming_match_evaluation WHERE group_id=?`, group.ID).Scan(ctx, &repaired); err != nil {
			t.Fatal(err)
		}
		var repairedFence persistence.IncomingMatchProviderFence
		if err := json.Unmarshal(repaired.Fences, &repairedFence); err != nil {
			t.Fatal(err)
		}
		if repaired.Revision == legacy.Revision || !slices.Equal(repairedFence.ReleaseKeys, sealed.ReleaseIDs) || providerRequests.Load() != requests {
			t.Fatalf("legacy review not repaired to sealed shortlist: revision=%s fence=%+v", repaired.Revision, repairedFence)
		}
		if err := detector.Refresh(ctx); err != nil {
			t.Fatalf("refresh repaired review: %v", err)
		}
		var stableRevision string
		if err := database.NewRaw(`SELECT evaluation_revision FROM incoming_match_evaluation WHERE group_id=?`, group.ID).Scan(ctx, &stableRevision); err != nil {
			t.Fatal(err)
		}
		if stableRevision != repaired.Revision || providerRequests.Load() != requests {
			t.Fatalf("repaired review was not stable: revision=%s want=%s", stableRevision, repaired.Revision)
		}
		return
	}
	var currentGroupingEpoch int64
	if err := database.NewRaw(`SELECT revision FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &currentGroupingEpoch); err != nil || currentGroupingEpoch == groupingEpoch {
		t.Fatalf("unrelated grouping epoch=%d err=%v; expected advance from %d", currentGroupingEpoch, err, groupingEpoch)
	}

	// Apply is target-scoped: advancing the unrelated grouping epoch again must
	// not invalidate this sealed run's unchanged group, generation, or authority.
	if _, err := database.NewRaw(`UPDATE incoming_grouping_state SET revision=revision+1,needs_refresh=false WHERE singleton=true`).Exec(ctx); err != nil {
		t.Fatalf("advance unrelated grouping epoch before matching apply: %v", err)
	}
	// A later lookup sees the same recording in another position and context.
	// It must not invalidate the already queued apply for this edition.
	const siblingID = "55555555-4444-4555-8555-555555555555"
	siblingResponse := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Sibling Album","media":[{"track-count":1,"track-offset":0,"tracks":[
		{"id":"77777777-7777-4777-8777-777777777777","title":"Sibling Track","number":"2","position":1,"recording":{"id":"66666666-6666-4666-8666-666666666666",
		"title":"Different embedded title","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}]}}
	]}]}`, siblingID, artistID))
	siblingGraph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: siblingResponse}})
	if err != nil {
		t.Fatalf("normalize sibling release: %v", err)
	}
	siblingTicket, err := cache.BeginRefresh(ctx, sourceID, "release-lookup:"+siblingID, configuration.Identity)
	if err != nil {
		t.Fatalf("start sibling lookup: %v", err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: siblingTicket, FetchedAt: time.Now().UTC(), Payload: siblingResponse, Graph: siblingGraph,
	}); err != nil {
		t.Fatalf("accept sibling release: %v", err)
	}
	var sharedRecordingTitle string
	if err := database.NewRaw(`SELECT title FROM provider_recording WHERE provider_id=? AND provider_key=?`,
		providerID, "66666666-6666-4666-8666-666666666666").Scan(ctx, &sharedRecordingTitle); err != nil || sharedRecordingTitle != "" {
		t.Fatalf("a release lookup wrote shared recording title %q: %v", sharedRecordingTitle, err)
	}
	var apply struct {
		OperationID uuid.UUID `bun:"id"`
		RiverJobID  int64     `bun:"river_job_id"`
		Attempt     int       `bun:"attempt"`
	}
	if err := database.NewRaw(`SELECT operation.id,operation.river_job_id,operation.attempt
		FROM matching_apply_request request JOIN operation ON operation.id=request.apply_operation_id
		WHERE request.group_id=? AND request.parent_run_id=?`, group.ID, parentID).Scan(ctx, &apply); err != nil {
		t.Fatalf("read durable matching apply child: %v", err)
	}
	if apply.OperationID == uuid.Nil || apply.RiverJobID < 1 || apply.Attempt < 1 {
		t.Fatalf("durable matching apply child=%+v; want operation, River delivery, and attempt", apply)
	}
	applyJob, err := client.JobGet(ctx, apply.RiverJobID)
	if err != nil || applyJob.Queue != persistence.MatchingLocalQueue {
		t.Fatalf("apply River job = %+v, %v; want queue %q", applyJob, err, persistence.MatchingLocalQueue)
	}
	runtime, err := registry.ReadRuntimeSettings(ctx)
	if err != nil {
		t.Fatalf("read runtime settings before enabling automatic publication: %v", err)
	}
	enabled := true
	if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{
		PublicationAutoCompleteAlbums: &enabled,
		ExpectedToolsDirectory:        &runtime.ToolsDirectory,
		ExpectedOutputDirectory:       &runtime.OutputDirectory,
		Expected: &settings.RuntimeSettingsExpected{
			PublicationAutoCompleteAlbums: &runtime.PublicationAutoCompleteAlbums,
		},
	}); err != nil {
		t.Fatalf("enable automatic album publication: %v", err)
	}
	if err := applyWorker.Work(ctx, &river.Job[persistence.MatchingApplyOperationArgs]{
		JobRow: &rivertype.JobRow{ID: apply.RiverJobID, Attempt: apply.Attempt},
		Args:   persistence.MatchingApplyOperationArgs{OperationID: apply.OperationID},
	}); err != nil {
		t.Fatalf("run real matching apply worker: %v", err)
	}
	applied, err := repository.GetOperation(ctx, apply.OperationID)
	if err != nil || applied.State != "succeeded" || applied.Stage != "applied" {
		t.Fatalf("matching apply child state/stage=%s/%s err=%v; want succeeded/applied", applied.State, applied.Stage, err)
	}
	var receiptOutcome string
	if err := database.NewRaw(`SELECT outcome FROM matching_apply_receipt WHERE apply_operation_id=? AND group_id=?`, apply.OperationID, group.ID).Scan(ctx, &receiptOutcome); err != nil || receiptOutcome != "applied" {
		t.Fatalf("matching apply receipt outcome=%q err=%v; want applied", receiptOutcome, err)
	}
	var queuedPhotos int
	if err := database.NewRaw(`SELECT count(*) FROM river_job job
		JOIN provider_local_artist binding ON binding.local_artist_id::text=job.args->>'artist_id'
		JOIN provider_artist artist ON artist.provider_id=binding.provider_id AND artist.id=binding.provider_artist_id
		WHERE job.kind=? AND job.queue=? AND job.args->>'artist_mbid'=artist.provider_key AND artist.provider_key=?`,
		(persistence.LibraryArtistPhotoArgs{}).Kind(), persistence.LibraryArtistPhotoQueue, artistID).
		Scan(ctx, &queuedPhotos); err != nil || queuedPhotos != 1 {
		t.Fatalf("matching apply queued %d exact artist photo jobs before any sweep, err=%v; want 1", queuedPhotos, err)
	}
	albumDelivery := scheduledAutomaticAlbumDelivery(t, ctx, database, apply.OperationID)
	album, err := repository.ReadPublicationAutoAlbumDelivery(ctx, apply.OperationID, albumDelivery)
	if err != nil || album == nil || len(album.Scope) != 1 || len(album.Scope[0].WorkIDs) != 1 {
		t.Fatalf("complete edition did not yield the exact automatic album handoff: value=%+v err=%v", album, err)
	}
	if _, err := database.NewRaw(`UPDATE incoming_grouping_state SET needs_refresh=true WHERE singleton=true`).Exec(ctx); err != nil {
		t.Fatalf("mark incoming grouping dirty: %v", err)
	}
	if dirty, err := repository.ReadPublicationAutoAlbumDelivery(ctx, apply.OperationID, albumDelivery); !errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) || dirty != nil {
		t.Fatalf("dirty grouping album read=%+v err=%v; want deferred request", dirty, err)
	}
	if _, err := database.NewRaw(`UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton=true`).Exec(ctx); err != nil {
		t.Fatalf("restore incoming grouping: %v", err)
	}
	if err := fetch.EnsureArtistDiscography(ctx, artistID); err != nil {
		t.Fatalf("persist the complete artist catalog: %v", err)
	}
	var discographyCount int
	if err := database.NewRaw(`SELECT release_count FROM provider_artist_discography WHERE artist_mbid=?`, artistID).Scan(ctx, &discographyCount); err != nil || discographyCount != 101 {
		t.Fatalf("local artist discography count=%d err=%v; want all 101 releases", discographyCount, err)
	}
	var materialized struct {
		Count          int    `bun:"count"`
		Selected       bool   `bun:"selected"`
		Compatible     bool   `bun:"compatible"`
		DecisionMethod string `bun:"decision_method"`
	}
	if err := database.NewRaw(`SELECT count(*) AS count, bool_and(selected) AS selected, bool_and(compatible) AS compatible,
		min(decision_method) AS decision_method FROM track_source WHERE media_variant_id=?`, group.Members[0]).Scan(ctx, &materialized); err != nil {
		t.Fatalf("read automatically materialized source association: %v", err)
	}
	if materialized.Count != 1 || materialized.Selected || !materialized.Compatible || materialized.DecisionMethod != "automatic" {
		t.Fatalf("automatically materialized source association=%+v; want exactly one compatible, unselected automatic association", materialized)
	}
	var trackTitle, trackArtist, recordingTitle string
	var recordingCredits int
	if err := database.NewRaw(`SELECT lt.title,COALESCE(ta.name,''),lr.title,
		(SELECT count(*) FROM recording_artist ra WHERE ra.recording_id=lr.id)
		FROM track_source ts JOIN local_track lt ON lt.id=ts.track_id
		JOIN release_track rt ON rt.track_id=lt.id JOIN local_recording lr ON lr.id=rt.recording_id
		LEFT JOIN track_artist ta ON ta.track_id=lt.id WHERE ts.media_variant_id=?`, group.Members[0]).
		Scan(ctx, &trackTitle, &trackArtist, &recordingTitle, &recordingCredits); err != nil ||
		trackTitle != "Fixture Track" || trackArtist != "Fixture Artist" || recordingTitle != "" || recordingCredits != 0 {
		t.Fatalf("materialized wrong metadata scope: track=%q/%q recording=%q/%d err=%v", trackTitle, trackArtist, recordingTitle, recordingCredits, err)
	}
	var afterApply struct {
		EvaluationRevision string    `bun:"evaluation_revision"`
		TargetRunID        uuid.UUID `bun:"target_run_id"`
		FenceVersion       int       `bun:"fence_version"`
		AuthorityMode      string    `bun:"matching_authority_mode"`
		AuthorityRevision  int64     `bun:"matching_authority_revision"`
		CaptureDigest      []byte    `bun:"target_capture_digest"`
	}
	if err := database.NewRaw(`SELECT evaluation_revision,target_run_id,fence_version,matching_authority_mode,
		matching_authority_revision,target_capture_digest FROM incoming_match_evaluation WHERE group_id=?`, group.ID).Scan(ctx, &afterApply); err != nil {
		t.Fatalf("read evaluation authority after apply: %v", err)
	}
	if afterApply.EvaluationRevision != header.EvaluationRevision || afterApply.TargetRunID != parentID || afterApply.FenceVersion != 2 ||
		afterApply.AuthorityMode != header.MatchingAuthorityMode || afterApply.AuthorityRevision != header.MatchingAuthorityRevision ||
		!bytes.Equal(afterApply.CaptureDigest, admissionCaptureDigest) {
		t.Fatalf("evaluation header authority changed during apply: %+v; original=%+v", afterApply, header)
	}
	var runAuthority struct {
		TargetGeneration    int64 `bun:"target_generation"`
		AuthorityRevision   int64 `bun:"authority_revision"`
		GenerationHighWater int64 `bun:"high_water"`
	}
	if err := database.NewRaw(`SELECT target.target_generation,target.authority_revision,generation.high_water
		FROM matching_run_target target JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
		WHERE target.run_id=? AND target.group_id=? AND generation.current_run_id=target.run_id`, parentID, group.ID).Scan(ctx, &runAuthority); err != nil {
		t.Fatalf("read current matching run generation after apply: %v", err)
	}
	if runAuthority.TargetGeneration != runAuthority.GenerationHighWater || runAuthority.AuthorityRevision != header.MatchingAuthorityRevision {
		t.Fatalf("matching run authority/generation after apply=%+v; want unchanged current target", runAuthority)
	}
	var pendingMatchingDeliveries int
	if err := database.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL`, parentID).Scan(ctx, &pendingMatchingDeliveries); err != nil || pendingMatchingDeliveries != 0 {
		t.Fatalf("pending matching deliveries for completed parent=%d err=%v; want none (provider wakes are settled and consumed)", pendingMatchingDeliveries, err)
	}
	verifyAutomaticMatchedAlbumWaitsForSavedCover(t, ctx, fixture, repository, client, *album, editionMBID)
	artistSearchEmpty.Store(true)
	if _, err := fetch.SearchArtists(ctx, "artist:Fixture Artist", 0, 1); err != nil {
		t.Fatalf("accept changed artist search: %v", err)
	}
	detector := service.NewArtistMatchingReviewRefreshDetector(repository, evaluator, repository).WithArtistRetrieval(fetch)
	if err := detector.Refresh(ctx); err != nil {
		t.Fatalf("refresh open artist review after catalog evidence changed: %v", err)
	}
	requestMu.Lock()
	searchCount := artistSearches
	requestMu.Unlock()
	if searchCount != 2 {
		t.Fatalf("artist searches=%d; want only the acquisition and explicit provider refresh", searchCount)
	}
	var refreshed struct {
		Revision   string `bun:"evaluation_revision"`
		ReviewOnly bool   `bun:"review_only"`
		ApplyCount int    `bun:"apply_count"`
	}
	if err := database.NewRaw(`SELECT evaluation_revision,
		jsonb_exists(evaluation_evidence,'provider_refresh_review') AS review_only,
		(SELECT count(*) FROM matching_apply_request WHERE group_id=?) AS apply_count
		FROM incoming_match_evaluation WHERE group_id=?`, group.ID, group.ID).Scan(ctx, &refreshed); err != nil {
		t.Fatalf("read refreshed artist review: %v", err)
	}
	review, err := persistence.NewIncomingMatchCandidateRepository(database).GetReviewSnapshot(ctx, group.ID)
	if err != nil || review == nil || review.Header != nil || refreshed.Revision != header.EvaluationRevision || refreshed.ReviewOnly || refreshed.ApplyCount != 1 {
		t.Fatalf("dormant artist review=%+v refreshed=%+v err=%v; want hidden review, preserved evaluation evidence and no new apply work", review, refreshed, err)
	}
	if _, err := database.NewRaw(`UPDATE matching_run SET immutable_plan=jsonb_set(immutable_plan,'{schema_version}','99'::jsonb) WHERE id=?`, parentID).Exec(ctx); err != nil {
		t.Fatalf("corrupt completed run plan version for negative fence check: %v", err)
	}
	if _, exists, err := repository.GetMatchingRunFence(ctx, parentID); err == nil || exists {
		t.Fatalf("unknown matching run fence exists=%t err=%v; want a validation error", exists, err)
	}
}

type observingMatchingPublisher struct {
	*persistence.SetupManagerRepository
	beforePublish func(persistence.IncomingMatchEvaluation)
}

type reviewRefreshPublisherInterceptor struct {
	*persistence.SetupManagerRepository
	beforePublish func()
}

func (publisher reviewRefreshPublisherInterceptor) PublishArtistMatchingReviewRefresh(ctx context.Context, candidate persistence.ArtistMatchingReviewRefreshCandidate, evaluation persistence.IncomingMatchEvaluation) (bool, error) {
	publisher.beforePublish()
	return publisher.SetupManagerRepository.PublishArtistMatchingReviewRefresh(ctx, candidate, evaluation)
}

func (publisher observingMatchingPublisher) PublishMatchingEvaluationForDelivery(ctx context.Context, id uuid.UUID, attempt int, jobID, epoch int64, evaluation persistence.IncomingMatchEvaluation, expected map[uuid.UUID]*string) (bool, error) {
	publisher.beforePublish(evaluation)
	return publisher.SetupManagerRepository.PublishMatchingEvaluationForDelivery(ctx, id, attempt, jobID, epoch, evaluation, expected)
}

type testArchiveTransport func(*http.Request) (*http.Response, error)

func (transport testArchiveTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func verifyAutomaticMatchedAlbumWaitsForSavedCover(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, repository *persistence.SetupManagerRepository,
	client persistence.RiverInserter, album persistence.PublicationAutoAlbumRequest, editionMBID string,
) {
	t.Helper()
	db := fixture.database
	library := persistence.NewLibraryRepository(db)
	metadata := service.NewLibraryMetadataService(library)
	current, err := metadata.Read(ctx, librarymetadata.ScopeRelease, album.ReleaseID, album.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	// Clearing the output tag must not remove the exact provider binding from
	// the cover gate.
	if _, err := metadata.Update(ctx, librarymetadata.ScopeRelease, album.ReleaseID, album.ReleaseID, current.Revision,
		map[string]json.RawMessage{"release_mbid": json.RawMessage(`{"state":"explicit_empty"}`)}); err != nil {
		t.Fatalf("clear the output MBID without changing the provider binding: %v", err)
	}
	archiveUnavailable := true
	requests := 0
	archive := coverart.NewClient(&http.Client{Transport: testArchiveTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		path := "/release/" + editionMBID
		if request.URL.Path != path && request.URL.Path != path+"/front" {
			t.Errorf("unexpected Cover Art Archive request: %s", request.URL)
		}
		status := http.StatusNotFound
		if archiveUnavailable {
			status = http.StatusServiceUnavailable
		}
		return &http.Response{StatusCode: status, Request: request, Body: http.NoBody}, nil
	})})
	artwork := service.NewProviderArtwork(library, archive, service.NewReleaseArtworkScheduler(library, client))
	platform := tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}
	publications := service.NewLibraryPublications(repository, fixture.registry, client, platform).
		WithPublicationArtwork(artwork).WithPublicationCommands(matchingRecheckHashCommands{})
	albumWorker := NewPublicationAutoAlbumWorker(repository, publications)
	albumWorker.SetArtworkDeferrer(repository, client)
	coverWorker := NewLibraryEditionArtworkWorker(artwork)
	coverWorker.SetPublicationArtworkCompleter(repository, client)

	deliverAlbum := func(delivery uuid.UUID) {
		t.Helper()
		if err := albumWorker.Work(ctx, &river.Job[persistence.PublicationAutoAlbumArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1},
			Args:   persistence.PublicationAutoAlbumArgs{ApplyOperationID: album.ApplyOperationID, Delivery: delivery},
		}); err != nil {
			t.Fatalf("deliver automatic album %s: %v", delivery, err)
		}
	}
	assertPublicationJobs := func(assets, installs int) {
		t.Helper()
		var gotAssets, gotInstalls int
		err := db.NewRaw(`SELECT count(*) FILTER (WHERE kind=?),count(*) FILTER (WHERE kind=?)
			FROM river_job`, (publication.AssetsArgs{}).Kind(), (publication.TrackArgs{}).Kind()).
			Scan(ctx, &gotAssets, &gotInstalls)
		if err != nil || gotAssets != assets || gotInstalls != installs {
			t.Fatalf("publication jobs assets/install = %d/%d (%v); want %d/%d", gotAssets, gotInstalls, err, assets, installs)
		}
	}

	deliverAlbum(album.Delivery)
	assertPublicationJobs(0, 0)
	if requests != 0 {
		t.Fatalf("album admission contacted Cover Art Archive %d times", requests)
	}
	var coverJobID int64
	if err := db.NewRaw(`SELECT job.id FROM scan_pipeline_album AS attribution JOIN river_job AS job ON job.id=attribution.job_id
		WHERE attribution.apply_operation_id=? AND attribution.completed_at IS NULL
		AND job.kind=? AND job.args->>'release_mbid'=?`, album.ApplyOperationID, (service.LibraryEditionArtworkArgs{}).Kind(), editionMBID).
		Scan(ctx, &coverJobID); err != nil {
		t.Fatalf("read durable artwork handoff: %v", err)
	}
	coverExecution := startArtworkExecution(t, ctx, db, coverJobID)
	coverJob := &river.Job[service.LibraryEditionArtworkArgs]{
		JobRow: &rivertype.JobRow{ID: coverJobID, Attempt: coverExecution.Attempt, AttemptedAt: coverExecution.AttemptedAt},
		Args:   service.LibraryEditionArtworkArgs{ReleaseMBID: editionMBID},
	}
	if err := coverWorker.Work(ctx, coverJob); err == nil {
		t.Fatal("temporary Cover Art Archive failure was treated as readiness")
	}
	deliverAlbum(album.Delivery)
	assertPublicationJobs(0, 0)

	preparer := service.NewPublicationAssetPreparer(repository, client,
		service.NewPublicationLyricsResolver(fixture.registry, nil), fixture.registry, platform, nil)
	if len(album.Scope) != 1 {
		t.Fatalf("expected one album position, got %d", len(album.Scope))
	}
	lyricsArgs := persistence.AutomaticAlbumLyricsArgs{
		ApplyOperationID: album.ApplyOperationID, Delivery: album.Delivery, PositionID: album.Scope[0].PositionID,
	}
	var lyricsJobID int64
	if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?
		AND args->>'delivery'=? AND args->>'position_id'=?`, lyricsArgs.Kind(),
		lyricsArgs.ApplyOperationID.String(), lyricsArgs.Delivery.String(), lyricsArgs.PositionID.String()).Scan(ctx, &lyricsJobID); err != nil {
		t.Fatalf("read exact lyrics prerequisite: %v", err)
	}
	setMatchingRiverJobRunning(t, ctx, db, lyricsJobID)
	var lyricsAttemptedAt *time.Time
	if err := db.NewRaw(`SELECT attempted_at FROM river_job WHERE id=?`, lyricsJobID).Scan(ctx, &lyricsAttemptedAt); err != nil {
		t.Fatal(err)
	}
	if err := NewAutomaticAlbumLyricsWorker(preparer, repository).Work(ctx, &river.Job[persistence.AutomaticAlbumLyricsArgs]{
		JobRow: &rivertype.JobRow{ID: lyricsJobID, Attempt: 1, AttemptedAt: lyricsAttemptedAt}, Args: lyricsArgs,
	}); err != nil {
		t.Fatalf("prepare automatic album lyrics: %v", err)
	}
	assertPublicationJobs(0, 0)
	archiveUnavailable = false
	coverExecution = startArtworkExecution(t, ctx, db, coverJobID)
	coverJob.Attempt = coverExecution.Attempt
	coverJob.AttemptedAt = coverExecution.AttemptedAt
	for range 2 {
		if err := coverWorker.Work(ctx, coverJob); err != nil {
			t.Fatalf("persist definitive absence and wake position: %v", err)
		}
	}
	positionArgs := persistence.AutomaticAlbumPositionArgs(lyricsArgs)
	var positionJobID int64
	if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?
		AND args->>'delivery'=? AND args->>'position_id'=?`, positionArgs.Kind(),
		positionArgs.ApplyOperationID.String(), positionArgs.Delivery.String(), positionArgs.PositionID.String()).Scan(ctx, &positionJobID); err != nil {
		t.Fatalf("read exact ready position: %v", err)
	}
	setMatchingRiverJobRunning(t, ctx, db, positionJobID)
	var positionAttemptedAt *time.Time
	if err := db.NewRaw(`SELECT attempted_at FROM river_job WHERE id=?`, positionJobID).Scan(ctx, &positionAttemptedAt); err != nil {
		t.Fatal(err)
	}
	if err := NewAutomaticAlbumPositionWorker(publications, repository, nil).Work(ctx, &river.Job[persistence.AutomaticAlbumPositionArgs]{
		JobRow: &rivertype.JobRow{ID: positionJobID, Attempt: 1, AttemptedAt: positionAttemptedAt}, Args: positionArgs,
	}); err != nil {
		t.Fatalf("admit ready automatic album position: %v", err)
	}
	assertPublicationJobs(0, 1)
}

// matchingReconciliationRegistrationWorker lets the integration fixture insert
// the durable outbox job; the test explicitly drives the claimed admission path.
type matchingReconciliationRegistrationWorker struct {
	river.WorkerDefaults[persistence.IncomingMatchingReconcileJobArgs]
}

func (*matchingReconciliationRegistrationWorker) Work(context.Context, *river.Job[persistence.IncomingMatchingReconcileJobArgs]) error {
	return nil
}
