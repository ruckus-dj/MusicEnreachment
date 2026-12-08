//go:build integration

package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// This exercises the durable path end to end: HTTP API intent admission via
// StartProviderOperation, River persistence, and the production worker's fetch.
func TestProviderFetchWorkerRiverDispatchPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	repo := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	var requests atomic.Int32
	var releaseBody atomic.Value
	releaseBody.Store(`{"id":"11111111-1111-4111-8111-111111111111","title":"Fixture Release","media":[],"score":100,"unknown_top_level":"preserve-release-lookup"}`)
	status := atomic.Int32{}
	status.Store(http.StatusOK)
	payload := `{"count":0,"offset":0,"created":"2026-01-01T00:00:00Z","releases":[]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body := payload
		path := strings.TrimSuffix(r.URL.Path, "/")
		switch {
		case path == "/ws/2/release" && r.URL.Query().Get("query") == "artist:test":
		case path == "/ws/2/recording" && r.URL.Query().Get("query") == "recording:test":
			body = `{"count":0,"offset":0,"created":"2026-01-01T00:00:00Z","recordings":[],"unknown_top_level":"preserve-recording-search"}`
		case path == "/ws/2/artist" && r.URL.Query().Get("query") == "artist:lookup":
			body = `{"count":1,"offset":0,"created":"2026-01-01T00:00:00Z","artists":[{"id":"33333333-3333-4333-8333-333333333333","name":"Fixture Artist","disambiguation":"band","unknown_top_level":"preserve-artist-search"}]}`
		case path == "/ws/2/artist/33333333-3333-4333-8333-333333333333":
			body = `{"id":"33333333-3333-4333-8333-333333333333","name":"Fixture Artist","sort-name":"Fixture Artist","genres":[]}`
		case path == "/ws/2/release" && r.URL.Query().Get("artist") == "33333333-3333-4333-8333-333333333333":
			body = `{"release-count":1,"release-offset":0,"releases":[{"id":"44444444-4444-4444-8444-444444444444","title":"Fixture Artist Album","date":"2001","disambiguation":"catalog edition","label-info":[{"catalog-number":"CAT-1"}],"unknown_top_level":"preserve-artist-release-browse"}]}`
		case r.URL.Path == "/ws/2/release/11111111-1111-4111-8111-111111111111":
			body = releaseBody.Load().(string)
		case r.URL.Path == "/ws/2/recording/22222222-2222-4222-8222-222222222222":
			body = `{"id":"22222222-2222-4222-8222-222222222222","title":"Fixture Recording","releases":[],"score":100,"unknown_top_level":"preserve-recording-lookup"}`
		default:
			t.Errorf("unexpected provider request: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Timeout: 3 * time.Second}, nil)
	cache := persistence.NewProviderCacheRepository(db)
	operations := service.NewOperations(repo)
	fetch := service.NewProviderFetchService(registry, factory, cache).WithDurableOperations(repo, nil)
	worker := NewProviderFetchWorker(fetch, operations)
	client, listenerPool, err := StartWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listenerPool.Close()
	defer stopRiverClient(t, client)
	// Wire the enqueueing service after River has been constructed.
	fetch = service.NewProviderFetchService(registry, factory, cache).WithDurableOperations(repo, client)
	worker.fetch = fetch
	events, stopEvents := client.Subscribe(river.EventKindJobCompleted)
	defer stopEvents()

	start := func(refresh bool) *persistence.Operation {
		t.Helper()
		op, err := fetch.StartProviderOperation(ctx, "release_search", "artist:test", 0, 1, refresh)
		if err != nil {
			t.Fatalf("start provider operation: %v", err)
		}
		awaitRiverCompletion(t, ctx, events, *op.RiverJobID)
		return readScanDispatchOperation(t, ctx, repo, op.ID)
	}
	first := start(false)
	if first.State != "succeeded" || first.Stage != "provider_response_saved" || requests.Load() != 1 {
		t.Fatalf("first delivery state=%s/%s HTTP calls=%d", first.State, first.Stage, requests.Load())
	}
	// The captured source endpoint is self-hosted, so the initial delivery must
	// use that provider pool instead of the generic public queue.
	if first.RiverJobID == nil {
		t.Fatal("first provider delivery has no River job")
	}
	firstJob, err := client.JobGet(ctx, *first.RiverJobID)
	if err != nil || firstJob.Queue != persistence.MusicBrainzFetchQueue {
		t.Fatalf("first provider job queue = %v, %v; want %q", firstJob, err, persistence.MusicBrainzFetchQueue)
	}
	// A duplicate invocation carrying the original durable job identity sees
	// the terminal operation and must not issue another provider request.
	if err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
		JobRow: &rivertype.JobRow{ID: *first.RiverJobID},
		Args:   service.ProviderFetchOperationArgs{OperationID: first.ID},
	}); err != nil {
		t.Fatalf("duplicate worker delivery: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("duplicate delivery made HTTP request; calls=%d", requests.Load())
	}
	if len(first.InputSnapshot) == 0 || json.Valid(first.InputSnapshot) == false {
		t.Fatalf("missing persisted intent: %s", first.InputSnapshot)
	}
	// Independent discovery requests each fetch; terminal redelivery above does not.
	second := start(false)
	if second.State != "succeeded" || second.Stage != "provider_response_saved" || requests.Load() != 2 {
		t.Fatalf("second search state=%s/%s HTTP calls=%d", second.State, second.Stage, requests.Load())
	}
	before, err := cache.GetCurrentCachedResponse(ctx, *first.ProviderSourceID, *first.ProviderCacheKey, *first.ProviderConfigurationIdentity)
	if err != nil || before != nil {
		t.Fatalf("shared search response=%v err=%v; want miss", before, err)
	}
	status.Store(http.StatusBadGateway)
	beforeRefreshRequests := requests.Load()
	failed := start(true)
	if requests.Load() <= beforeRefreshRequests {
		t.Fatal("explicit refresh failed without an HTTP request")
	}
	if failed.State != "failed" || failed.Stage != persistence.MusicBrainzUnavailableStage || failed.SafeError == nil {
		t.Fatalf("refresh failure operation: %#v", failed)
	}
	after, err := cache.GetCurrentCachedResponse(ctx, *first.ProviderSourceID, *first.ProviderCacheKey, *first.ProviderConfigurationIdentity)
	if err != nil || after != nil {
		t.Fatalf("shared search response after failed refresh=%v err=%v; want miss", after, err)
	}

	// All supported operation kinds dispatch through the same persisted intent
	// and production worker path. Only lookup responses use the shared cache.
	status.Store(http.StatusOK)
	retried, err := service.NewOperationsWithRiver(repo, client).Retry(ctx, failed.ID)
	if err != nil {
		t.Fatalf("retry provider operation: %v", err)
	}
	if retried.RiverJobID == nil || *retried.RiverJobID == *failed.RiverJobID {
		t.Fatalf("provider retry did not get a new delivery: %+v", retried)
	}
	retryJob, err := client.JobGet(ctx, *retried.RiverJobID)
	if err != nil || retryJob.Queue != persistence.MusicBrainzFetchQueue {
		t.Fatalf("provider retry job = %+v, %v; want queue %q", retryJob, err, persistence.MusicBrainzFetchQueue)
	}
	awaitRiverCompletion(t, ctx, events, *retried.RiverJobID)
	assertOperationState(t, ctx, repo, retried.ID, "succeeded")

	for _, tc := range []struct {
		kind, input, wantRaw, entityKind, entityKey string
	}{
		{"release_lookup", "11111111-1111-4111-8111-111111111111", "preserve-release-lookup", "", ""},
		{"recording_search", "recording:test", "preserve-recording-search", "", ""},
		{"recording_lookup", "22222222-2222-4222-8222-222222222222", "preserve-recording-lookup", "", ""},
		{"artist_search", " artist:lookup ", "preserve-artist-search", "artist", "33333333-3333-4333-8333-333333333333"},
		{"artist_release_browse", "33333333-3333-4333-8333-333333333333", "preserve-artist-release-browse", "release", "44444444-4444-4444-8444-444444444444"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			op, err := fetch.StartProviderOperation(ctx, tc.kind, tc.input, 0, 1, false)
			if err != nil {
				t.Fatalf("start operation: %v", err)
			}
			awaitRiverCompletion(t, ctx, events, *op.RiverJobID)
			finished := readScanDispatchOperation(t, ctx, repo, op.ID)
			if finished.State != "succeeded" || finished.Stage != "provider_response_saved" {
				t.Fatalf("operation state=%s/%s", finished.State, finished.Stage)
			}
			cached, err := cache.GetCurrentCachedResponse(ctx, *finished.ProviderSourceID, *finished.ProviderCacheKey, *finished.ProviderConfigurationIdentity)
			if strings.HasSuffix(tc.kind, "_search") || tc.kind == "artist_release_browse" {
				if err != nil || cached != nil {
					t.Fatalf("shared discovery response=%v err=%v; want miss", cached, err)
				}
			} else if err != nil || cached == nil || !json.Valid(cached.Payload) || !strings.Contains(string(cached.Payload), tc.wantRaw) {
				t.Fatalf("lookup raw response=%v err=%v; want %q", cached, err, tc.wantRaw)
			}
			if tc.entityKind != "" {
				var fields string
				if err := db.NewRaw(`SELECT fields FROM provider_source_entity WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, *finished.ProviderSourceID, tc.entityKind, tc.entityKey).Scan(ctx, &fields); err != nil {
					t.Fatalf("read persisted %s projection: %v", tc.entityKind, err)
				}
				if fields == "" || (tc.kind == "artist_release_browse" && strings.Contains(fields, "normalized_tracks")) {
					t.Fatalf("unexpected sparse graph projection: %s", fields)
				}
			}
		})
	}

	// A partial refresh cannot replace the last accepted projection. A legacy
	// partial cache entry must not be captured as a successful lookup either.
	const releaseID = "11111111-1111-4111-8111-111111111111"
	const partial = `{"id":"11111111-1111-4111-8111-111111111111","title":"Partial","media":[{"track-count":2,"track-offset":0,"tracks":[]}]}`
	startLookup := func(refresh bool) *persistence.Operation {
		t.Helper()
		op, err := fetch.StartProviderOperation(ctx, "release_lookup", releaseID, 0, 1, refresh)
		if err != nil {
			t.Fatal(err)
		}
		awaitRiverCompletion(t, ctx, events, *op.RiverJobID)
		return readScanDispatchOperation(t, ctx, repo, op.ID)
	}
	readProjection := func(sourceID uuid.UUID) string {
		t.Helper()
		var fields string
		if err := db.NewRaw(`SELECT fields::text FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, sourceID, releaseID).Scan(ctx, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	accepted, err := fetch.PrepareOperation(ctx, "release_lookup", releaseID, 0, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	beforeProjection := readProjection(*accepted.ProviderSourceID)
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		time.Now().Add(-time.Duration(settings.DefaultMusicBrainzMetadataTTLHours+1)*time.Hour), *accepted.ProviderSourceID, releaseID); err != nil {
		t.Fatal(err)
	}
	var beforeReceipts int
	if err := db.NewRaw(`SELECT count(*) FROM matching_fallback_lookup_receipt`).Scan(ctx, &beforeReceipts); err != nil {
		t.Fatal(err)
	}
	releaseBody.Store(partial)
	beforeRequests := requests.Load()
	failedLookup := startLookup(true)
	if failedLookup.State != "failed" || requests.Load() <= beforeRequests || readProjection(*accepted.ProviderSourceID) != beforeProjection {
		t.Fatalf("partial refresh state=%s, calls=%d, projection changed=%t", failedLookup.State, requests.Load()-beforeRequests, readProjection(*accepted.ProviderSourceID) != beforeProjection)
	}
	var afterReceipts int
	if err := db.NewRaw(`SELECT count(*) FROM matching_fallback_lookup_receipt`).Scan(ctx, &afterReceipts); err != nil || afterReceipts != beforeReceipts {
		t.Fatalf("partial lookup receipts before=%d after=%d err=%v", beforeReceipts, afterReceipts, err)
	}
	if _, err := db.NewRaw(`UPDATE provider_response_cache SET payload=?::jsonb WHERE provider_source_id=? AND cache_key=?`, partial, *accepted.ProviderSourceID, *accepted.ProviderCacheKey).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	beforeRequests = requests.Load()
	legacy := startLookup(false)
	if legacy.State != "failed" || requests.Load() <= beforeRequests || readProjection(*accepted.ProviderSourceID) != beforeProjection {
		t.Fatalf("legacy cache state=%s/%s calls=%d or projection changed", legacy.State, legacy.Stage, requests.Load()-beforeRequests)
	}
	releaseBody.Store(`{"id":"11111111-1111-4111-8111-111111111111","title":"Recovered","media":[]}`)
	beforeRequests = requests.Load()
	recovered := startLookup(false)
	if recovered.State != "succeeded" || recovered.Stage != "provider_response_saved" || requests.Load() <= beforeRequests || !strings.Contains(readProjection(*accepted.ProviderSourceID), "Recovered") {
		t.Fatalf("legacy cache recovery state=%s/%s calls=%d", recovered.State, recovered.Stage, requests.Load()-beforeRequests)
	}
}

func TestProviderFetchWorkerArtistLookupPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	repo := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	const artistID = "33333333-3333-4333-8333-333333333333"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/ws/2/artist/"+artistID {
			t.Errorf("unexpected request: %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + artistID + `","name":"Fixture Artist","sort-name":"Fixture Artist"}`))
	}))
	defer server.Close()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Timeout: 3 * time.Second}, nil)
	fetch := service.NewProviderFetchService(registry, factory, cache).WithDurableOperations(repo, nil)
	worker := NewProviderFetchWorker(fetch, service.NewOperations(repo))
	client, pool, err := StartWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	defer stopRiverClient(t, client)
	fetch = service.NewProviderFetchService(registry, factory, cache).WithDurableOperations(repo, client)
	worker.fetch = fetch
	events, stop := client.Subscribe(river.EventKindJobCompleted)
	defer stop()
	for i := 0; i < 3; i++ {
		op, err := fetch.StartProviderOperation(ctx, "artist_lookup", artistID, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if op.Kind != "provider_artist_lookup" || *op.ProviderCacheKey != "artist-lookup:"+artistID {
			t.Fatalf("unexpected operation: %+v", op)
		}
		awaitRiverCompletion(t, ctx, events, *op.RiverJobID)
		finished := readScanDispatchOperation(t, ctx, repo, op.ID)
		if finished.State != "succeeded" {
			if finished.SafeError != nil {
				t.Fatalf("lookup did not succeed: %+v error=%s", finished, *finished.SafeError)
			}
			t.Fatalf("lookup did not succeed: %+v", finished)
		}
		if i == 0 {
			// A legacy unversioned projection must not make its cached payload reusable.
			if _, err := db.NewRaw(`UPDATE provider_source_entity SET content_revision=NULL, last_successful_check_at=NULL
				WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`,
				*op.ProviderSourceID, artistID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`DELETE FROM provider_source_entity_change
				WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`,
				*op.ProviderSourceID, artistID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("artist lookup requests = %d, want 2", requests.Load())
	}
}

// Exercise an actual registered fallback lookup, not just an unrelated explicit
// lookup: the accepted receipt remains authoritative across a later failed
// delivery and a legacy cache entry.
func TestFallbackLookupReceiptSurvivesPartialDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	fixture := newAnalysisDispatchFixtureWithMetadata(t)
	db := fixture.database
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const releaseID = "90000000-0000-4000-8000-0000000000f1"
	const partialReleaseID = "90000000-0000-4000-8000-0000000000f4"
	const pregapReleaseID = "90000000-0000-4000-8000-0000000000f5"
	const recordingID = "90000000-0000-4000-8000-0000000000f3"
	const valid = `{"id":"` + releaseID + `","title":"Captured Album","artist-credit":[],"media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"90000000-0000-4000-8000-0000000000f2","position":1,"number":"1","title":"Receipt Track","recording":{"id":"` + recordingID + `","title":"Receipt Track"}}]}]}`
	const partial = `{"id":"` + partialReleaseID + `","title":"Partial","media":[{"track-count":2,"track-offset":0,"tracks":[]}]}`
	const recoveredPayload = `{"id":"` + partialReleaseID + `","title":"Recovered","artist-credit":[],"media":[]}`
	const pregapMain = `{"id":"90000000-0000-4000-8000-0000000000f6","position":1,"number":"1","title":"Main","recording":{"id":"90000000-0000-4000-8000-0000000000f7","title":"Main"}}`
	const pregapTrack = `{"id":"90000000-0000-4000-8000-0000000000f8","position":0,"number":"0","title":"Hidden","recording":{"id":"90000000-0000-4000-8000-0000000000f9","title":"Hidden"}}`
	const pregapPayload = `{"id":"` + pregapReleaseID + `","title":"Pregap Album","artist-credit":[],"media":[{"track-count":1,"track-offset":0,"pregap":` + pregapTrack + `,"tracks":[` + pregapMain + `]}]}`
	var lookupBody atomic.Value
	lookupBody.Store(partial)
	var partialFirst atomic.Bool
	var lookupRequests atomic.Int32
	var pregapRequests atomic.Int32
	var releaseRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/ws/2/recording":
			_, _ = w.Write([]byte(`{"created":"2026-10-12T00:00:00Z","count":1,"offset":0,"recordings":[{"id":"` + recordingID + `","title":"Receipt Track","releases":[{"id":"` + releaseID + `","title":"Captured Album"},{"id":"` + partialReleaseID + `","title":"Other Edition"},{"id":"` + pregapReleaseID + `","title":"Pregap Album"}]}]}`))
		case "/ws/2/release/" + releaseID:
			releaseRequests.Add(1)
			if partialFirst.Load() {
				_, _ = w.Write([]byte(`{"id":"` + releaseID + `","title":"Partial","media":[{"track-count":2,"track-offset":0,"tracks":[]}]}`))
			} else {
				_, _ = w.Write([]byte(valid))
			}
		case "/ws/2/release/" + partialReleaseID:
			lookupRequests.Add(1)
			_, _ = w.Write([]byte(lookupBody.Load().(string)))
		case "/ws/2/release/" + pregapReleaseID:
			pregapRequests.Add(1)
			_, _ = w.Write([]byte(pregapPayload))
		default:
			t.Errorf("unexpected provider request: %s", r.URL)
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer server.Close()
	repo := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	factory := service.NewProviderFactory(registry, nil, nil, server.Client(), nil)
	operations := service.NewOperations(repo)
	fetch := service.NewProviderFetchService(registry, factory, cache)
	worker := NewProviderFetchWorker(fetch, operations)
	client, pool, err := PrepareWithWorkers(ctx, fixture.databaseURL, db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
		river.AddWorker(workers, &MatchingEvaluationWorker{})
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
		river.AddWorker(workers, &matchingReconciliationRegistrationWorker{})
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repo.SetRiverInserter(client)
	operations = service.NewOperationsWithRiver(repo, client)
	fetch = fetch.WithDurableOperations(repo, client)
	worker.operations, worker.fetch = operations, fetch
	analysis := fixture.startWithMetadata(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *analysis.RiverJobID)
	stopRiverClient(t, fixture.client)
	prepareMatchingPublicationAdmissionFixture(t, ctx, fixture)
	if _, err := db.NewRaw(`UPDATE media_metadata_result SET observed_tags='{"ALBUM":["Captured Album"],"TITLE":["Receipt Track"]}'::jsonb`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	grouping := persistence.NewIncomingGroupingRepository(db)
	if err := service.NewIncomingGroups(grouping).Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	groups, err := grouping.List(ctx)
	if err != nil || len(groups) != 1 {
		t.Fatalf("fallback groups=%d err=%v", len(groups), err)
	}
	inventory := persistence.NewSourceInventoryRepository(db)
	var event persistence.IncomingMatchingReconcileEvent
	if err := db.NewSelect().Model(&event).Where("reason = ?", "analysis_success").Order("created_at ASC").Order("id ASC").Limit(1).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if err := inventory.DispatchPendingMatchingReconciliations(ctx, client); err != nil {
		t.Fatal(err)
	}
	eventPtr, err := inventory.GetIncomingMatchingReconciliationEvent(ctx, event.ID)
	if err != nil || eventPtr == nil || eventPtr.RegisteredJobID == nil {
		t.Fatalf("reconciliation event=%+v err=%v", eventPtr, err)
	}
	event = *eventPtr
	epoch, claimed, err := inventory.ClaimIncomingMatchingReconciliationDelivery(ctx, event.ID, *event.RegisteredJobID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim reconciliation: %v claimed=%t", err, claimed)
	}
	plan, artistBearing := policy.PlanFallbackQueries([]map[string][]string{{"ALBUM": {"Captured Album"}, "TITLE": {"Receipt Track"}}})
	if artistBearing || len(plan.Stages) == 0 || plan.Stages[0].Kind != "album_track" {
		t.Fatalf("fallback plan=%+v artistBearing=%t", plan, artistBearing)
	}
	stage := plan.Stages[0]
	kind, _, ok := policy.ProviderKindForFallbackStage(stage.Kind)
	if !ok {
		t.Fatal("fallback stage has no provider kind")
	}
	search, err := fetch.PrepareOperation(ctx, strings.TrimPrefix(kind, "provider_"), stage.Query, stage.Offset, stage.Limit, false)
	if err != nil {
		t.Fatal(err)
	}
	parentID := uuid.New()
	admitted, err := repo.AdmitAutomaticFallbackMatchingRun(ctx, client, persistence.AutomaticFallbackMatchingAdmission{
		Parent:     &persistence.Operation{ID: parentID, Kind: "matching_evaluation_v1", State: "queued", Stage: "waiting_provider", InputSnapshot: json.RawMessage(`{}`), Attempt: 1},
		ParentArgs: persistence.MatchingEvaluationWakeArgs{OperationID: parentID},
		Provider:   persistence.MatchingProviderRequest{Operation: search, Args: service.ProviderFetchOperationArgs{OperationID: search.ID}},
		Source:     persistence.AutomaticFallbackProviderSource{ID: *search.ProviderSourceID, ProviderID: *search.ProviderID, Endpoint: search.ProviderEndpoint, ConfigurationIdentity: *search.ProviderConfigurationIdentity},
		GroupID:    groups[0].ID, ExpectedGroupRevision: groups[0].Revision, PolicyVersion: service.MatchingPolicyVersion,
		Plan:    policy.TypedFallbackQueryPlan{SchemaVersion: plan.SchemaVersion, Stages: plan.Stages},
		EventID: event.ID, EventRiverJobID: *event.RegisteredJobID, EventRiverAttempt: 1, EventDeliveryEpoch: epoch,
	})
	if err != nil {
		t.Fatalf("admit fallback: %v", err)
	}
	parentID = admitted.OriginalRunID
	runProvider := func(id uuid.UUID) *persistence.Operation {
		t.Helper()
		op, err := repo.GetOperation(ctx, id)
		if err != nil || op.RiverJobID == nil {
			t.Fatalf("provider operation=%+v err=%v", op, err)
		}
		setMatchingRiverJobRunning(t, ctx, db, *op.RiverJobID)
		if err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.ProviderFetchOperationArgs{OperationID: id}}); err != nil {
			t.Fatal(err)
		}
		op, err = repo.GetOperation(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	if op := runProvider(search.ID); op.State != "succeeded" {
		t.Fatalf("fallback search state=%s/%s", op.State, op.Stage)
	}
	var wakeID int64
	if err := db.NewRaw(`SELECT river_job_id FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL ORDER BY river_job_id DESC LIMIT 1`, parentID).Scan(ctx, &wakeID); err != nil {
		t.Fatal(err)
	}
	setMatchingRiverJobRunning(t, ctx, db, wakeID)
	claim, outcome, err := repo.ClaimMatchingDelivery(ctx, parentID, 1, wakeID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim matching wake: %+v %v %v", claim, outcome, err)
	}
	acquisition := service.NewMatchingAcquisitionService(repo, fetch, client)
	changed, handled, err := acquisition.Advance(ctx, parentID, 1, wakeID, claim)
	if err != nil || !handled || !changed {
		t.Fatalf("advance fallback: changed=%t handled=%t err=%v", changed, handled, err)
	}
	snapshot, exists, err := repo.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || snapshot.Phase != persistence.MatchingAcquisitionFallbackHydration {
		t.Fatalf("fallback hydration=%+v exists=%t err=%v", snapshot, exists, err)
	}
	var manifest struct {
		Lookups []struct {
			RequestID uuid.UUID `json:"request_id"`
			ReleaseID string    `json:"release_id"`
		} `json:"lookups"`
	}
	if err := json.Unmarshal(snapshot.Output, &manifest); err != nil || len(manifest.Lookups) != 3 {
		t.Fatalf("lookup manifest=%s err=%v", snapshot.Output, err)
	}
	var lookupID, partialLookupID, pregapLookupID uuid.UUID
	for _, lookup := range manifest.Lookups {
		switch lookup.ReleaseID {
		case releaseID:
			lookupID = lookup.RequestID
		case partialReleaseID:
			partialLookupID = lookup.RequestID
		case pregapReleaseID:
			pregapLookupID = lookup.RequestID
		}
	}
	if lookupID == uuid.Nil || partialLookupID == uuid.Nil || pregapLookupID == uuid.Nil {
		t.Fatalf("missing registered lookup in %s", snapshot.Output)
	}
	if op := runProvider(lookupID); op.State != "succeeded" || op.Stage != "provider_response_saved" {
		t.Fatalf("fallback lookup state=%s/%s", op.State, op.Stage)
	}
	receipt, err := repo.GetMatchingFallbackLookupReceipt(ctx, parentID, lookupID)
	if err != nil || receipt == nil || receipt.PayloadSHA256 == "" || receipt.ProjectionSHA256 == "" || receipt.AcceptedAt == "" {
		t.Fatalf("accepted lookup receipt=%+v err=%v", receipt, err)
	}
	payloadHash, projectionHash := sha256.Sum256(receipt.Payload), sha256.Sum256(receipt.AcceptedProjection)
	if receipt.PayloadSHA256 != hex.EncodeToString(payloadHash[:]) || receipt.ProjectionSHA256 != hex.EncodeToString(projectionHash[:]) ||
		!strings.Contains(string(receipt.Payload), `"Receipt Track"`) || !strings.Contains(string(receipt.AcceptedProjection), releaseID) {
		t.Fatalf("accepted receipt content or hashes invalid: %+v", receipt)
	}
	receiptJSON, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var acceptedProjection string
	if err := db.NewRaw(`SELECT fields::text FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, *search.ProviderSourceID, releaseID).Scan(ctx, &acceptedProjection); err != nil {
		t.Fatal(err)
	}
	// Reuse a complete pregap response without a network request.
	if err := musicbrainz.ValidateLookupPayload("release", pregapReleaseID, []byte(pregapPayload)); err != nil {
		t.Fatalf("pregap cache fixture is invalid: %v", err)
	}
	pregapGraph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: pregapReleaseID, Raw: json.RawMessage(pregapPayload)}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := cache.BeginRefresh(ctx, *search.ProviderSourceID, "release-lookup:"+pregapReleaseID, *search.ProviderConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: []byte(pregapPayload), Graph: pregapGraph}); err != nil {
		t.Fatalf("seed pregap projection: %v", err)
	}
	if op := runProvider(pregapLookupID); op.State != "succeeded" || op.Stage != "provider_cache_reused" || pregapRequests.Load() != 0 {
		t.Fatalf("pregap cache delivery=%s/%s network calls=%d", op.State, op.Stage, pregapRequests.Load())
	}
	pregapReceipt, err := repo.GetMatchingFallbackLookupReceipt(ctx, parentID, pregapLookupID)
	if err != nil || pregapReceipt == nil {
		t.Fatalf("pregap receipt=%+v err=%v", pregapReceipt, err)
	}
	var accepted persistence.ProviderMatchingSnapshot
	if err := json.Unmarshal(pregapReceipt.AcceptedProjection, &accepted); err != nil || len(accepted.Releases) != 1 {
		t.Fatalf("pregap accepted projection=%s err=%v", pregapReceipt.AcceptedProjection, err)
	}
	tracks := accepted.Releases[0].Tracks
	if len(tracks) != 2 || tracks[0].Position != 0 || tracks[0].DisplayedNumber != "0" || tracks[0].RecordingProviderKey != "90000000-0000-4000-8000-0000000000f9" ||
		tracks[1].Position != 1 || tracks[1].RecordingProviderKey != "90000000-0000-4000-8000-0000000000f7" {
		t.Fatalf("pregap accepted positions=%+v", tracks)
	}
	var fields struct {
		Tracks []persistence.ProviderNormalizedTrack `json:"normalized_tracks"`
	}
	if err := json.Unmarshal(accepted.Releases[0].Fields, &fields); err != nil || len(fields.Tracks) != 2 ||
		fields.Tracks[0].Position != 0 || fields.Tracks[0].DisplayedNumber != "0" ||
		fields.Tracks[1].Position != 1 || fields.Tracks[1].DisplayedNumber != "1" {
		t.Fatalf("pregap normalized tracks=%+v err=%v", fields.Tracks, err)
	}
	pregapReceiptJSON, err := json.Marshal(pregapReceipt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		time.Now().Add(-time.Duration(settings.DefaultMusicBrainzMetadataTTLHours+1)*time.Hour), *search.ProviderSourceID, pregapReleaseID); err != nil {
		t.Fatal(err)
	}
	pregapRefresh, err := fetch.StartProviderOperation(ctx, "release_lookup", pregapReleaseID, 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if op := runProvider(pregapRefresh.ID); op.State != "succeeded" || op.Stage != "provider_response_saved" || pregapRequests.Load() != 1 {
		t.Fatalf("pregap refresh=%s/%s network calls=%d", op.State, op.Stage, pregapRequests.Load())
	}
	pregapAfter, err := repo.GetMatchingFallbackLookupReceipt(ctx, parentID, pregapLookupID)
	if err != nil || pregapAfter == nil {
		t.Fatalf("pregap receipt after refresh=%+v err=%v", pregapAfter, err)
	}
	pregapAfterJSON, err := json.Marshal(pregapAfter)
	if err != nil || string(pregapAfterJSON) != string(pregapReceiptJSON) {
		t.Fatalf("pregap receipt changed: before=%s after=%s err=%v", pregapReceiptJSON, pregapAfterJSON, err)
	}
	// Also refresh the same release as the accepted receipt, so the projection
	// preservation assertion exercises a genuine overwrite attempt.
	partialFirst.Store(true)
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		time.Now().Add(-time.Duration(settings.DefaultMusicBrainzMetadataTTLHours+1)*time.Hour), *search.ProviderSourceID, releaseID); err != nil {
		t.Fatal(err)
	}
	beforeReleaseRequests := releaseRequests.Load()
	refresh, err := fetch.StartProviderOperation(ctx, "release_lookup", releaseID, 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if op := runProvider(refresh.ID); op.State != "failed" || releaseRequests.Load() <= beforeReleaseRequests {
		t.Fatalf("partial refresh state=%s/%s calls=%d", op.State, op.Stage, releaseRequests.Load()-beforeReleaseRequests)
	}
	if op := runProvider(partialLookupID); op.State != "failed" {
		t.Fatalf("partial lookup state=%s/%s", op.State, op.Stage)
	}
	after, err := repo.GetMatchingFallbackLookupReceipt(ctx, parentID, lookupID)
	if err != nil || after == nil {
		t.Fatalf("read preserved receipt=%+v err=%v", after, err)
	}
	afterJSON, err := json.Marshal(after)
	if err != nil || string(afterJSON) != string(receiptJSON) {
		t.Fatalf("receipt changed: before=%s after=%s err=%v", receiptJSON, afterJSON, err)
	}
	var projection string
	var count int
	if err := db.NewRaw(`SELECT fields::text FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, *search.ProviderSourceID, releaseID).Scan(ctx, &projection); err != nil || projection != acceptedProjection {
		t.Fatalf("accepted projection changed: %v", err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM matching_fallback_lookup_receipt WHERE request_id=?`, partialLookupID).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("partial delivery receipt count=%d err=%v", count, err)
	}
	// Legacy cache mutation simulates data accepted by an older version; the
	// subsequent delivery itself still uses the real worker and network.
	if _, err := db.NewRaw(`UPDATE provider_response_cache SET payload=?::jsonb,fetched_at=now() WHERE provider_source_id=? AND cache_key=?`, partial, *search.ProviderSourceID, "release-lookup:"+partialReleaseID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	lookupBody.Store(recoveredPayload)
	before := lookupRequests.Load()
	recovery, err := fetch.StartProviderOperation(ctx, "release_lookup", partialReleaseID, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if op := runProvider(recovery.ID); op.State != "succeeded" || op.Stage != "provider_response_saved" || lookupRequests.Load() <= before {
		t.Fatalf("legacy recovery=%s/%s requests=%d", op.State, op.Stage, lookupRequests.Load()-before)
	}
	recovered, err := cache.GetCurrentCachedResponse(ctx, *search.ProviderSourceID, "release-lookup:"+partialReleaseID, *search.ProviderConfigurationIdentity)
	if err != nil || recovered == nil || !strings.Contains(string(recovered.Payload), `"Recovered"`) {
		t.Fatalf("recovered cache=%+v err=%v", recovered, err)
	}
	after, err = repo.GetMatchingFallbackLookupReceipt(ctx, parentID, lookupID)
	if err != nil || after == nil {
		t.Fatalf("read receipt after recovery=%+v err=%v", after, err)
	}
	afterJSON, err = json.Marshal(after)
	if err != nil || string(afterJSON) != string(receiptJSON) {
		t.Fatalf("recovery changed receipt: before=%s after=%s err=%v", receiptJSON, afterJSON, err)
	}
}

func TestAcoustIDLookupAndRetryUseOwnQueuePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo := persistence.NewSetupManagerRepository(db)
	inventory := persistence.NewSourceInventoryRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetAcoustIDApplicationKey(ctx, "queue-test-key"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeScanDispatchFile(t, filepath.Join(dir, "track.flac"), "audio bytes")
	root, err := service.NewSourceRoots(inventory, registry).Create(ctx, "Source", dir, service.SourceProcessingModeInPlace)
	if err != nil {
		t.Fatal(err)
	}
	location := registerAnalysisDispatchLocation(t, ctx, db, root, "track.flac", 1)
	work := persistence.SourceAnalysisWork{
		ID: uuid.New(), LocationID: location.ID, SourceRootID: root.ID,
		ConfiguredPath: root.ConfiguredPath, InventoryPath: root.ConfiguredPath,
		RelativePath: location.RelativePath, SizeBytes: location.SizeBytes, Mtime: location.Mtime,
		OriginScanOperationID: uuid.New(),
	}
	if err := inventory.StoreSourceAnalysisWork(ctx, &work, nil); err != nil {
		t.Fatal(err)
	}
	fingerprintID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO media_fingerprint_result
		(id,fpcalc_version,version_banner,algorithm_namespace,algorithm_id,fingerprint,reported_duration,calculated_at,applied_operation_id,parser_contract_version,winning_result_id)
		VALUES (?,'1.5.1','fpcalc version 1.5.1','chromaprint',1,'AQAA',180,now(),?,1,?)`, fingerprintID, uuid.New(), fingerprintID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_step
		(work_id,step,state,success_fingerprint_result_id,success_reuse_origin)
		VALUES (?,'fingerprint','succeeded',?,'executed')`, work.ID, fingerprintID); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","results":[]}`))
	}))
	defer server.Close()
	factory := service.NewProviderFactory(registry, nil, nil, nil, acoustid.NewClientWithEndpoint(server.Client(), nil, server.URL))
	fetch := service.NewProviderFetchService(registry, factory, persistence.NewProviderCacheRepository(db))
	worker := NewProviderFetchWorker(fetch, service.NewOperations(repo))
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fetch.WithDurableOperations(repo, client)
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	defer unsubscribe()

	assertAcoustIDDelivery := func(operation *persistence.Operation, wantState string) {
		t.Helper()
		if operation.RiverJobID == nil {
			t.Fatal("AcoustID operation has no delivery")
		}
		job, err := client.JobGet(ctx, *operation.RiverJobID)
		if err != nil {
			t.Fatal(err)
		}
		if job.Queue != service.AcoustIDFetchQueue {
			t.Fatalf("AcoustID delivery queue = %q; want %q", job.Queue, service.AcoustIDFetchQueue)
		}
		awaitRiverCompletion(t, ctx, events, job.ID)
		assertOperationState(t, ctx, repo, operation.ID, wantState)
	}
	first, err := fetch.StartAcoustIDLookup(ctx, work.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	assertAcoustIDDelivery(first, "failed")
	retry, err := service.NewOperationsWithRiver(repo, client).Retry(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertAcoustIDDelivery(retry, "succeeded")
	if requests.Load() != 2 {
		t.Fatalf("AcoustID requests = %d; want one per explicit attempt", requests.Load())
	}
}

func TestSelfHostedProviderFetchesIndependentKeysConcurrentlyPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	firstStarted, secondStarted, releaseFirst := make(chan struct{}), make(chan struct{}), make(chan struct{})
	firstRelease, secondRelease := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	var sameKeyRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := `{"count":0,"offset":0,"created":"2026-01-01T00:00:00Z","releases":[]}`
		if r.URL.Query().Get("query") == "artist:same" {
			switch sameKeyRequests.Add(1) {
			case 1:
				close(firstStarted)
				body = `{"count":1,"offset":0,"created":"2026-01-01T00:00:00Z","releases":[{"id":"` + firstRelease + `","title":"First"}]}`
			case 2:
				close(secondStarted)
				body = `{"count":1,"offset":0,"created":"2026-01-01T00:00:00Z","releases":[{"id":"` + secondRelease + `","title":"Second"}]}`
			}
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	factory := service.NewProviderFactory(registry, nil, nil, server.Client(), nil)
	fetch := service.NewProviderFetchService(registry, factory, persistence.NewProviderCacheRepository(db))
	worker := NewProviderFetchWorker(fetch, service.NewOperations(repo))
	client, listener, err := PrepareWithWorkersAndCapacity(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
	}, WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 3, MusicBrainzUsesSelfHosted: true})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fetch.WithDurableOperations(repo, client)
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	unblock := sync.OnceFunc(func() { close(releaseFirst) })
	defer unblock()
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	defer unsubscribe()

	start := func(query string) *persistence.Operation {
		t.Helper()
		op, err := fetch.StartProviderOperation(ctx, "release_search", query, 0, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		if op.RiverJobID == nil {
			t.Fatal("provider operation has no delivery")
		}
		return op
	}
	first := start("artist:same")
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	duplicate := start("artist:same")
	other := start("artist:other")
	select {
	case <-secondStarted:
	case <-ctx.Done():
		t.Fatal("second same-key search did not start independently")
	}
	remaining := map[int64]bool{*first.RiverJobID: true, *duplicate.RiverJobID: true, *other.RiverJobID: true}
	for len(remaining) != 0 {
		select {
		case event := <-events:
			if event.Job.ID == *other.RiverJobID {
				assertOperationState(t, ctx, repo, other.ID, "succeeded")
				unblock()
			} else if remaining[*other.RiverJobID] {
				t.Fatal("blocked same-key delivery finished before the different-key delivery")
			}
			delete(remaining, event.Job.ID)
		case <-ctx.Done():
			t.Fatalf("waiting for provider deliveries %v: %v", remaining, ctx.Err())
		}
	}
	for _, op := range []*persistence.Operation{first, duplicate} {
		finished := readScanDispatchOperation(t, ctx, repo, op.ID)
		if finished.State != "succeeded" || finished.Stage != "provider_response_saved" {
			var safeError string
			if finished.SafeError != nil {
				safeError = *finished.SafeError
			}
			t.Fatalf("same-key search operation=%+v safe error=%q", finished, safeError)
		}
	}
	if requests := sameKeyRequests.Load(); requests != 2 {
		t.Fatalf("HTTP requests for the same key = %d; want two independent fetches", requests)
	}
	var accepted int
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key IN (?, ?)`, *first.ProviderSourceID, firstRelease, secondRelease).Scan(ctx, &accepted); err != nil || accepted != 2 {
		t.Fatalf("accepted independent release projections=%d err=%v; want both", accepted, err)
	}
}

// Manual first publication must hand an incomplete artist discography to the
// provider queue. This exercises the durable operation, repeated admission
// reuse, the production worker, and the completion marker without any HTTP work
// inside the admission request.
func TestProviderFetchWorkerCompletesArtistDiscographyPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	repo := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	artistID := "33333333-3333-4333-8333-333333333333"
	releaseID := "44444444-4444-4444-8444-444444444444"
	var requests atomic.Int32
	var artistRequests atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimSuffix(r.URL.Path, "/")
		if path == "/ws/2/artist/"+artistID {
			artistRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"` + artistID + `","name":"Fixture Artist","genres":[]}`))
			return
		}
		if path != "/ws/2/release" || r.URL.Query().Get("artist") != artistID {
			t.Errorf("unexpected provider request: %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		requests.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"release-count":1,"release-offset":0,"releases":[{"id":"` + releaseID + `","title":"Fixture Artist Album","date":"2001"}]}`))
	}))
	defer server.Close()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Timeout: 3 * time.Second}, nil)
	cache := persistence.NewProviderCacheRepository(db)
	operations := service.NewOperations(repo)
	fetch := service.NewProviderFetchService(registry, factory, cache)
	worker := NewProviderFetchWorker(fetch, operations)
	client, listenerPool, err := PrepareWithWorkersAndCapacity(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
	}, WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 1, MusicBrainzUsesSelfHosted: true})
	if err != nil {
		t.Fatal(err)
	}
	defer listenerPool.Close()
	fetch.WithDurableOperations(repo, client)
	worker.fetch = fetch

	type startedOperation struct {
		operation *persistence.Operation
		err       error
	}
	const concurrentStarts = 4
	start := make(chan struct{})
	starts := make(chan startedOperation, concurrentStarts)
	for range concurrentStarts {
		go func() {
			<-start
			operation, err := fetch.StartArtistDiscographyOperation(ctx, artistID)
			starts <- startedOperation{operation: operation, err: err}
		}()
	}
	close(start)
	var first *persistence.Operation
	for range concurrentStarts {
		result := <-starts
		if result.err != nil || result.operation == nil {
			t.Fatalf("start artist discography operation: %v", result.err)
		}
		if first == nil {
			first = result.operation
		} else if first.ID != result.operation.ID {
			t.Fatalf("active discography operations = %s and %s; want one shared operation", first.ID, result.operation.ID)
		}
	}
	events, stopEvents := client.Subscribe(river.EventKindJobCompleted)
	if err := client.Start(ctx); err != nil {
		stopEvents()
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer stopEvents()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("waiting for discography provider request: %v", ctx.Err())
	}
	unblock()
	if first.RiverJobID == nil {
		t.Fatal("discography operation has no River job")
	}
	awaitRiverCompletion(t, ctx, events, *first.RiverJobID)
	completed := readScanDispatchOperation(t, ctx, repo, first.ID)
	if completed.State != "succeeded" || completed.Stage != "provider_response_saved" {
		t.Fatalf("discography operation state=%s/%s, want succeeded/provider_response_saved", completed.State, completed.Stage)
	}
	if completed.ProviderSourceID == nil || completed.ProviderConfigurationIdentity == nil {
		t.Fatal("discography operation lost its provider identity")
	}
	complete, err := cache.IsArtistDiscographyComplete(ctx, *completed.ProviderSourceID, *completed.ProviderConfigurationIdentity, artistID)
	if err != nil || !complete {
		t.Fatalf("artist discography completion = %v, %v; want complete", complete, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("discography HTTP requests = %d, want exactly one accepted page", requests.Load())
	}
}
