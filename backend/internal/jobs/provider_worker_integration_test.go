//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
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
			body = `{"id":"33333333-3333-4333-8333-333333333333","name":"Fixture Artist","genres":[]}`
		case path == "/ws/2/release" && r.URL.Query().Get("artist") == "33333333-3333-4333-8333-333333333333":
			body = `{"release-count":1,"release-offset":0,"releases":[{"id":"44444444-4444-4444-8444-444444444444","title":"Fixture Artist Album","date":"2001","disambiguation":"catalog edition","label-info":[{"catalog-number":"CAT-1"}],"unknown_top_level":"preserve-artist-release-browse"}]}`
		case r.URL.Path == "/ws/2/release/11111111-1111-4111-8111-111111111111":
			body = `{"id":"11111111-1111-4111-8111-111111111111","title":"Fixture Release","score":100,"unknown_top_level":"preserve-release-lookup"}`
		case r.URL.Path == "/ws/2/recording/22222222-2222-4222-8222-222222222222":
			body = `{"id":"22222222-2222-4222-8222-222222222222","title":"Fixture Recording","score":100,"unknown_top_level":"preserve-recording-lookup"}`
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
	// Ordinary requests reuse a successfully cached payload and never call HTTP.
	second := start(false)
	if second.State != "succeeded" || second.Stage != "provider_cache_reused" || requests.Load() != 1 {
		t.Fatalf("cache reuse state=%s/%s HTTP calls=%d", second.State, second.Stage, requests.Load())
	}
	before, err := cache.GetCurrentCachedResponse(ctx, *first.ProviderSourceID, *first.ProviderCacheKey, *first.ProviderConfigurationIdentity)
	if err != nil || before == nil {
		t.Fatalf("read cached response: response=%v err=%v", before, err)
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
	if err != nil || after == nil {
		t.Fatalf("read retained cache: response=%v err=%v", after, err)
	}
	if string(after.Payload) != string(before.Payload) || !reflect.DeepEqual(after.Revision, before.Revision) {
		t.Fatalf("failed refresh changed cached response: before=%#v after=%#v", before, after)
	}

	// All supported operation kinds dispatch through the same persisted intent
	// and production worker path; the adapter's captured raw body survives cache.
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
			if err != nil || cached == nil {
				t.Fatalf("cached response=%v err=%v", cached, err)
			}
			if !json.Valid(cached.Payload) || !strings.Contains(string(cached.Payload), tc.wantRaw) {
				t.Fatalf("raw response did not preserve unknown field: %s", cached.Payload)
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
	firstStarted, releaseFirst := make(chan struct{}), make(chan struct{})
	var sameKeyRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") == "artist:same" && sameKeyRequests.Add(1) == 1 {
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":0,"offset":0,"created":"2026-01-01T00:00:00Z","releases":[]}`))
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
	remaining := map[int64]bool{*first.RiverJobID: true, *duplicate.RiverJobID: true, *other.RiverJobID: true}
	for len(remaining) != 0 {
		select {
		case event := <-events:
			if event.Job.ID == *other.RiverJobID {
				assertOperationState(t, ctx, repo, other.ID, "succeeded")
				unblock()
			} else if remaining[*other.RiverJobID] {
				t.Fatal("same-key delivery finished before the in-flight response was released")
			}
			delete(remaining, event.Job.ID)
		case <-ctx.Done():
			t.Fatalf("waiting for provider deliveries %v: %v", remaining, ctx.Err())
		}
	}
	assertOperationState(t, ctx, repo, first.ID, "succeeded")
	assertOperationState(t, ctx, repo, duplicate.ID, "succeeded")
	if requests := sameKeyRequests.Load(); requests != 1 {
		t.Fatalf("HTTP requests for the same key = %d; want one and cache reuse", requests)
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
