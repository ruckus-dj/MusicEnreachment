//go:build integration

package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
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
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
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
	if requests.Load() != beforeRefreshRequests+1 {
		t.Fatal("explicit refresh must make exactly one HTTP request")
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
	releaseBody.Store(partial)
	beforeRequests := requests.Load()
	failedLookup := startLookup(true)
	if failedLookup.State != "failed" || requests.Load() <= beforeRequests || readProjection(*accepted.ProviderSourceID) != beforeProjection {
		t.Fatalf("partial refresh state=%s, calls=%d, projection changed=%t", failedLookup.State, requests.Load()-beforeRequests, readProjection(*accepted.ProviderSourceID) != beforeProjection)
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

type lookupSession struct {
	repo   *persistence.SetupManagerRepository
	fetch  *service.ProviderFetchService
	client *river.Client[*sql.Tx]
	events <-chan *river.Event
	stop   func()
}

func startLookupSession(t *testing.T, ctx context.Context, db *bun.DB, server *httptest.Server) lookupSession {
	t.Helper()
	repo := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	factory := service.NewProviderFactory(registry, nil, nil, server.Client(), acoustid.NewClientWithEndpoint(server.Client(), nil, server.URL))
	fetch := service.NewProviderFetchService(registry, factory, persistence.NewProviderCacheRepository(db))
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewProviderFetchWorker(fetch, service.NewOperations(repo)))
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
	})
	if err != nil {
		t.Fatal(err)
	}
	fetch.WithDurableOperations(repo, client)
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	stop := sync.OnceFunc(func() {
		unsubscribe()
		stopRiverClient(t, client)
		listener.Close()
	})
	if err := client.Start(ctx); err != nil {
		unsubscribe()
		listener.Close()
		t.Fatal(err)
	}
	return lookupSession{repo, fetch, client, events, stop}
}

func deleteLookupHistory(t *testing.T, ctx context.Context, repo *persistence.SetupManagerRepository, id uuid.UUID) {
	t.Helper()
	if err := repo.DeleteSucceededBefore(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected physical deletion of lookup %s: %v", id, err)
	}
}

func TestProviderFetchWorkerArtistLookupPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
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
	session := startLookupSession(t, ctx, db, server)
	defer func() { session.stop() }()
	for i := 0; i < 3; i++ {
		op, err := session.fetch.StartProviderOperation(ctx, "artist_lookup", artistID, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if op.Kind != "provider_artist_lookup" || *op.ProviderCacheKey != "artist-lookup:"+artistID {
			t.Fatalf("unexpected operation: %+v", op)
		}
		awaitRiverCompletion(t, ctx, session.events, *op.RiverJobID)
		finished := readScanDispatchOperation(t, ctx, session.repo, op.ID)
		if finished.State != "succeeded" {
			if finished.SafeError != nil {
				t.Fatalf("lookup did not succeed: %+v error=%s", finished, *finished.SafeError)
			}
			t.Fatalf("lookup did not succeed: %+v", finished)
		}
		if i == 1 {
			if requests.Load() != 2 {
				t.Fatalf("legacy projection was reused before cleanup: requests=%d", requests.Load())
			}
			session.stop()
			db = testpostgres.Reopen(t, db)
			deleteLookupHistory(t, ctx, persistence.NewSetupManagerRepository(db), op.ID)
			var name string
			if err := db.NewRaw(`SELECT name FROM provider_source_entity
				WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=? AND content_revision IS NOT NULL`,
				*op.ProviderSourceID, artistID).Scan(ctx, &name); err != nil || name != "Fixture Artist" {
				t.Fatalf("reopened artist = %q, err=%v", name, err)
			}
			session = startLookupSession(t, ctx, db, server)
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
func TestCurrentFallbackLookupsPreserveAcceptedReleaseProjectionPostgreSQL(t *testing.T) {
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
		case "/ws/2/release":
			_, _ = w.Write([]byte(`{"created":"2026-10-12T00:00:00Z","count":3,"offset":0,"releases":[{"id":"` + releaseID + `","title":"Captured Album"},{"id":"` + partialReleaseID + `","title":"Other Edition"},{"id":"` + pregapReleaseID + `","title":"Pregap Album"}]}`))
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
	if artistBearing || len(plan.Stages) == 0 || plan.Stages[0].Kind != "album" {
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
		GroupID:    groups[0].ID, ExpectedGroupRevision: groups[0].Revision,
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
	parent, err := repo.GetOperation(ctx, parentID)
	if err != nil || parent == nil || parent.RiverJobID == nil {
		t.Fatalf("read current fallback delivery: operation=%+v err=%v", parent, err)
	}
	wakeID := *parent.RiverJobID
	setMatchingRiverJobRunning(t, ctx, db, wakeID)
	acquisition := service.NewMatchingAcquisitionService(repo, fetch, client)
	handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, parentID, wakeID, 1)
	if err != nil || !handled || !changed {
		t.Fatalf("advance current fallback: changed=%t handled=%t err=%v", changed, handled, err)
	}
	var lookups []struct {
		RequestID uuid.UUID `bun:"request_id"`
		CacheKey  string    `bun:"cache_key"`
	}
	if err := db.NewRaw(`SELECT dependency.request_id,dependency.cache_key FROM matching_provider_dependency dependency
		JOIN operation child ON child.id=dependency.request_id WHERE dependency.parent_run_id=? AND child.kind='provider_release_lookup'`, parentID).Scan(ctx, &lookups); err != nil || len(lookups) != 3 {
		t.Fatalf("current fallback lookup dependencies=%+v err=%v", lookups, err)
	}
	byRelease := make(map[string]uuid.UUID, len(lookups))
	for _, lookup := range lookups {
		byRelease[strings.TrimPrefix(lookup.CacheKey, "release-lookup:")] = lookup.RequestID
	}
	lookupID, partialLookupID, pregapLookupID := byRelease[releaseID], byRelease[partialReleaseID], byRelease[pregapReleaseID]
	if lookupID == uuid.Nil || partialLookupID == uuid.Nil || pregapLookupID == uuid.Nil {
		t.Fatalf("missing lookup in %+v", lookups)
	}
	if op := runProvider(lookupID); op.State != "succeeded" || op.Stage != "provider_response_saved" {
		t.Fatalf("fallback lookup state=%s/%s", op.State, op.Stage)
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
	var fields struct {
		Tracks []persistence.ProviderNormalizedTrack `json:"normalized_tracks"`
	}
	var pregapFields []byte
	if err := db.NewRaw(`SELECT fields FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		*search.ProviderSourceID, pregapReleaseID).Scan(ctx, &pregapFields); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(pregapFields, &fields); err != nil || len(fields.Tracks) != 2 ||
		fields.Tracks[0].Position != 0 || fields.Tracks[0].DisplayedNumber != "0" || fields.Tracks[0].RecordingProviderKey != "90000000-0000-4000-8000-0000000000f9" ||
		fields.Tracks[1].Position != 1 || fields.Tracks[1].DisplayedNumber != "1" || fields.Tracks[1].RecordingProviderKey != "90000000-0000-4000-8000-0000000000f7" {
		t.Fatalf("pregap normalized tracks=%+v err=%v", fields.Tracks, err)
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
	// An invalid refresh must not overwrite the accepted provider projection.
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
	var projection string
	if err := db.NewRaw(`SELECT fields::text FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, *search.ProviderSourceID, releaseID).Scan(ctx, &projection); err != nil || projection != acceptedProjection {
		t.Fatalf("accepted projection changed: %v", err)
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
}

func TestAcoustIDLookupAndRetryUseOwnQueuePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	inventory := persistence.NewSourceInventoryRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	savePair := func(client, user string) {
		t.Helper()
		current, err := registry.ReadAcoustIDCredentials(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := registry.SaveAcoustIDCredentials(ctx, current.Revision, client, user); err != nil {
			t.Fatal(err)
		}
	}
	savePair("queue-test-key", "queue-test-user")
	dir := t.TempDir()
	root, err := service.NewSourceRoots(inventory, registry).Create(ctx, "Source", dir, service.SourceProcessingModeInPlace)
	if err != nil {
		t.Fatal(err)
	}
	insertFingerprint := func(t *testing.T, duration int) uuid.UUID {
		t.Helper()
		fingerprintID := uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO media_fingerprint_result
		(id,fpcalc_version,version_banner,algorithm_namespace,algorithm_id,fingerprint,reported_duration,calculated_at,applied_operation_id,parser_contract_version,winning_result_id)
		VALUES (?,'1.5.1','fpcalc version 1.5.1','chromaprint',1,'AQAA',?,now(),?,1,?)`, fingerprintID, duration, uuid.New(), fingerprintID); err != nil {
			t.Fatal(err)
		}
		return fingerprintID
	}
	seedWork := func(t *testing.T, name string, duration int, content string) uuid.UUID {
		t.Helper()
		writeScanDispatchFile(t, filepath.Join(dir, name), content)
		location := registerAnalysisDispatchLocation(t, ctx, db, root, name, 1)
		work := persistence.SourceAnalysisWork{
			ID: uuid.New(), LocationID: location.ID, SourceRootID: root.ID,
			ConfiguredPath: root.ConfiguredPath, InventoryPath: root.ConfiguredPath,
			RelativePath: location.RelativePath, SizeBytes: location.SizeBytes, Mtime: location.Mtime,
			OriginScanOperationID: uuid.New(),
		}
		if err := persistence.NewSourceInventoryRepository(db).StoreSourceAnalysisWork(ctx, &work, nil); err != nil {
			t.Fatal(err)
		}
		fingerprintID := insertFingerprint(t, duration)
		if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_step
		(work_id,step,state,success_fingerprint_result_id,success_reuse_origin)
		VALUES (?,'fingerprint','succeeded',?,'executed')`, work.ID, fingerprintID); err != nil {
			t.Fatal(err)
		}
		return work.ID
	}
	workID := seedWork(t, "track.flac", 180, "audio bytes")
	const recordingID = "11111111-1111-4111-8111-111111111111"
	var requests atomic.Int32
	durations := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case durations <- r.FormValue("duration"):
		default:
		}
		n := requests.Add(1)
		client, user := "queue-test-new-key", "queue-test-new-user"
		if n == 1 {
			client = "queue-test-key"
		}
		if n <= 2 {
			user = "queue-test-user"
		}
		if r.PostFormValue("client") != client || r.PostFormValue("user") != user {
			t.Error("AcoustID delivery did not use the current credential pair")
		}
		if n == 1 || r.FormValue("duration") == "183" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("provider-private-body " + client + " " + user))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.FormValue("duration") == "184" {
			_, _ = w.Write([]byte(`{"status":"ok","results":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","results":[{"score":0.9,"recordings":[{"id":"` + recordingID + `"}]}]}`))
	}))
	defer server.Close()
	session := startLookupSession(t, ctx, db, server)
	defer func() { session.stop() }()
	assertAcoustIDDelivery := func(t *testing.T, operation *persistence.Operation, wantState string) {
		t.Helper()
		if operation.RiverJobID == nil {
			t.Fatal("AcoustID operation has no delivery")
		}
		job, err := session.client.JobGet(ctx, *operation.RiverJobID)
		if err != nil {
			t.Fatal(err)
		}
		if job.Queue != service.AcoustIDFetchQueue {
			t.Fatalf("AcoustID delivery queue = %q; want %q", job.Queue, service.AcoustIDFetchQueue)
		}
		awaitRiverCompletion(t, ctx, session.events, job.ID)
		assertOperationState(t, ctx, session.repo, operation.ID, wantState)
	}
	first, err := session.fetch.StartAcoustIDLookup(ctx, workID, true)
	if err != nil {
		t.Fatal(err)
	}
	assertAcoustIDDelivery(t, first, "failed")
	failed, err := session.repo.GetOperation(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.SafeError == nil || !strings.Contains(*failed.SafeError, "HTTP 503") ||
		strings.Contains(*failed.SafeError, "queue-test-key") ||
		strings.Contains(*failed.SafeError, "queue-test-user") ||
		strings.Contains(*failed.SafeError, "provider-private-body") ||
		strings.Contains(*failed.SafeError, server.URL) {
		t.Fatalf("unsafe or imprecise AcoustID error: %v", failed.SafeError)
	}
	failedDelivery, err := session.client.JobGet(ctx, *failed.RiverJobID)
	if err != nil {
		t.Fatal(err)
	}
	diagnostic, recorded := readDeliveryDiagnostic(failedDelivery, failedDelivery.Attempt)
	if !recorded || !diagnostic.Failed || diagnostic.Reason != "http_status" || diagnostic.HTTPStatus != http.StatusServiceUnavailable ||
		strings.Contains(string(failedDelivery.Metadata), "queue-test-key") ||
		strings.Contains(string(failedDelivery.Metadata), "queue-test-user") ||
		strings.Contains(string(failedDelivery.Metadata), "provider-private-body") ||
		strings.Contains(string(failedDelivery.Metadata), server.URL) {
		t.Fatalf("AcoustID settlement lost or leaked its diagnostic: %+v", diagnostic)
	}
	newFingerprintID := insertFingerprint(t, 181)
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET success_fingerprint_result_id=?
		WHERE work_id=? AND step='fingerprint'`, newFingerprintID, workID); err != nil {
		t.Fatal(err)
	}
	savePair("queue-test-new-key", "queue-test-user")
	retry, err := service.NewOperationsWithRiver(session.repo, session.client).Retry(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.ProviderConfigurationIdentity == nil || retry.ProviderConfigurationIdentity == nil || *retry.ProviderConfigurationIdentity == *failed.ProviderConfigurationIdentity {
		t.Fatal("AcoustID retry retained the previous credential revision")
	}
	assertAcoustIDDelivery(t, retry, "succeeded")
	if requests.Load() != 2 {
		t.Fatalf("AcoustID requests = %d; want one per explicit attempt", requests.Load())
	}
	if got := []string{<-durations, <-durations}; got[0] != "180" || got[1] != "181" {
		t.Fatalf("AcoustID request durations = %v; want old input then current input on retry", got)
	}

	session.stop()
	// Leave an interrupted delivery in River while the previous lookup is retired.
	active, err := session.fetch.StartAcoustIDLookup(ctx, workID, false)
	if err != nil {
		t.Fatal(err)
	}
	active = readScanDispatchOperation(t, ctx, session.repo, active.ID)
	jobID := *active.RiverJobID
	epoch, claimed, err := session.repo.ClaimProviderOperationDelivery(ctx, active.ID, active.Attempt, jobID)
	if err != nil || !claimed {
		t.Fatalf("claim interrupted lookup: %v", err)
	}
	if err := service.NewOperations(session.repo).RunningForProviderDelivery(ctx, active, epoch, "fetching_acoustid"); err != nil {
		t.Fatal(err)
	}
	revision := *active.ProviderConfigurationIdentity
	ticket, err := persistence.NewProviderCacheRepository(db).BeginAcoustIDRefresh(ctx, *active.ProviderSourceID, *active.ProviderCacheKey, revision)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the running row locked in a separate transaction throughout cleanup.
	const expireClaim = `UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=? AND state='running'`
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, expireClaim, active.ID); err != nil {
		t.Fatal(err)
	}
	deleteLookupHistory(t, ctx, session.repo, retry.ID)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db = testpostgres.Reopen(t, db)
	repo := persistence.NewSetupManagerRepository(db)
	next, claimed, err := repo.ClaimProviderOperationDelivery(ctx, active.ID, active.Attempt, jobID)
	if err != nil || !claimed || next <= epoch {
		t.Fatalf("reclaim interrupted lookup: epoch=%d claimed=%t err=%v", next, claimed, err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	fence := persistence.ProviderDeliveryFence{OperationID: active.ID, Attempt: active.Attempt, RiverJobID: jobID, ExecutionEpoch: epoch}
	if err := cache.ApplyAcoustIDResponse(ctx, ticket, revision, time.Now(), []byte(`{"available":false}`), fence); err == nil || !strings.Contains(err.Error(), "operation delivery is stale") {
		t.Fatalf("stale response write: %v", err)
	}
	// A current delivery epoch cannot publish across a credential change.
	// Recovery and subsequent ordinary lookups can still reuse the accepted answer.
	registry = settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.DeleteAcoustIDUserKey(ctx); err != nil {
		t.Fatal(err)
	}
	fence.ExecutionEpoch = next
	if err := cache.ApplyAcoustIDResponse(ctx, ticket, revision, time.Now(), []byte(`{"available":false}`), fence); err == nil || !strings.Contains(err.Error(), "credential configuration changed") {
		t.Fatalf("response after user deletion: %v", err)
	}
	if _, err := db.ExecContext(ctx, expireClaim, active.ID); err != nil {
		t.Fatal(err)
	}
	session = startLookupSession(t, ctx, db, server)
	assertAcoustIDDelivery(t, active, "succeeded")
	if op, err := session.fetch.StartAcoustIDLookup(ctx, workID, true); err == nil || op != nil {
		t.Fatal("explicit refresh admitted without a user key")
	}

	// Recompute the same fingerprint under unrelated work and result IDs.
	otherWorkID := seedWork(t, "other.flac", 181, "audio bytes")
	reused, err := session.fetch.StartAcoustIDLookup(ctx, otherWorkID, false)
	if err != nil {
		t.Fatal(err)
	}
	assertAcoustIDDelivery(t, reused, "succeeded")
	response, err := cache.GetCachedResponse(ctx, *reused.ProviderSourceID, *reused.ProviderCacheKey)
	if err != nil || response == nil {
		t.Fatalf("read reused AcoustID response: %v", err)
	}
	var result acoustid.LookupResult
	if err := json.Unmarshal(response.Payload, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Available || len(result.Matches) != 1 || requests.Load() != 2 {
		t.Fatalf("reopened AcoustID evidence: available=%t matches=%d requests=%d", result.Available, len(result.Matches), requests.Load())
	}
	match := result.Matches[0]
	if len(match.RecordingIDs) != 1 || match.RecordingIDs[0] != recordingID || match.Score == nil || *match.Score != 0.9 {
		t.Fatalf("cached AcoustID match: recording IDs=%v score=%v", match.RecordingIDs, match.Score)
	}

	// Hold River deliveries until all competing admissions have returned.
	session.stop()
	savePair("queue-test-new-key", "queue-test-new-user")
	type observations struct {
		variant domain.MediaVariantID
		probe   uuid.UUID
	}
	variants := make(map[string]observations)
	file := func(t *testing.T, name, content string, duration int) domain.IdentificationFile {
		t.Helper()
		work := seedWork(t, name, duration, content)
		ids, exists := variants[content]
		if !exists {
			ids = observations{sha256.Sum256([]byte(content)), uuid.New()}
			variants[content] = ids
			if _, err := db.ExecContext(ctx, `WITH variant AS (INSERT INTO media_variant
				(size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm)
				VALUES (?,?,now(),'sha256') RETURNING size_bytes,source_sha256)
				INSERT INTO media_probe_result(id,size_bytes,source_sha256,analysis_policy_version,
				ffprobe_version,ffprobe_json,observed_tags,inspected_at,audio_stream_count)
				SELECT ?,size_bytes,source_sha256,1,'1','{"format":{"duration":"180"},"streams":[{"codec_type":"audio"}]}','{}',now(),1 FROM variant`,
				len(content), ids.variant, ids.probe); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_step
			(work_id,step,state,success_sha_variant_id,success_probe_result_id,success_reuse_origin)
			VALUES (?,'sha256','succeeded',?,NULL,'executed'),(?,'probe','succeeded',NULL,?,'executed'),
			(?,'metadata','not_requested',NULL,NULL,NULL)`, work, ids.variant, work, ids.probe, work); err != nil {
			t.Fatal(err)
		}
		return domain.IdentificationFile{FileID: name, WorkID: work, VariantID: ids.variant}
	}
	identify := func(t *testing.T, input domain.IdentificationFile, previous []domain.IdentificationResult, want domain.IdentificationState) []domain.IdentificationResult {
		t.Helper()
		got, err := session.fetch.IdentifyGroup(ctx, []domain.IdentificationFile{input}, previous)
		if err != nil || len(got) != 1 || got[0].FileID != input.FileID || got[0].VariantID != input.VariantID ||
			got[0].Code != "acoustid" || got[0].State != want || (want != domain.IdentificationReady && len(got[0].Candidates) != 0) {
			t.Fatalf("Identify %s = %+v, %v; want %s", input.FileID, got, err, want)
		}
		return got
	}
	delivery := func(t *testing.T, id uuid.UUID) *persistence.Operation {
		t.Helper()
		op, err := session.repo.GetOperation(ctx, id)
		if err != nil || op == nil || op.RiverJobID == nil {
			t.Fatalf("missing Identify delivery %s: %v", id, err)
		}
		return op
	}
	copies := []domain.IdentificationFile{file(t, "a.flac", "same", 182), file(t, "b.flac", "same", 182)}
	var pending [2][]domain.IdentificationResult
	var failures [2]error
	var admissions sync.WaitGroup
	start := make(chan struct{})
	for i := range copies {
		admissions.Go(func() {
			<-start
			pending[i], failures[i] = session.fetch.IdentifyGroup(ctx, copies[i:i+1], nil)
		})
	}
	close(start)
	admissions.Wait()
	for i, results := range pending {
		if failures[i] != nil || len(results) != 1 || results[0].State != domain.IdentificationPending ||
			results[0].FileID != copies[i].FileID || results[0].OperationID != pending[0][0].OperationID {
			t.Fatalf("copy %d admission: %+v, %v", i, results, failures[i])
		}
	}
	shared := delivery(t, pending[0][0].OperationID)
	releaseID := uuid.NewString()
	trial := service.IdentificationTrial{
		Sources: []matching.TrialSource{{ID: copies[1].FileID, Folders: []string{"x"}, File: matching.ExperimentFile{Tags: map[string][]string{"TITLE": {"Song"}}}}},
		Additional: []matching.TrialRelease{{ID: releaseID, Positions: []matching.TrialPosition{{
			Medium: 1, Ordinal: 1, RecordingMBID: recordingID, Track: matching.ExperimentTrack{Title: "Song"},
		}}}},
		Threshold: .7,
	}
	resume, winner, err := trial.Advance(ctx, session.fetch, copies[1:], pending[1])
	if err != nil || winner != nil || len(resume) != 1 || resume[0].State != domain.IdentificationPending || resume[0].OperationID != shared.ID {
		t.Fatalf("group advanced before delivery: %+v, %+v, %v", resume, winner, err)
	}
	session = startLookupSession(t, ctx, db, server)
	assertAcoustIDDelivery(t, shared, "succeeded")
	deleteLookupHistory(t, ctx, session.repo, shared.ID)
	_, winner, err = trial.Advance(ctx, session.fetch, copies[1:], resume)
	if err != nil || winner == nil || winner.ID != releaseID || winner.Selected[copies[1].FileID].RecordingMBID != recordingID {
		t.Fatalf("identification after history cleanup: winner=%+v, err=%v", winner, err)
	}
	identify(t, copies[0], pending[0], domain.IdentificationReady)
	identify(t, file(t, "later.flac", "same", 182), nil, domain.IdentificationReady)
	if requests.Load() != 3 {
		t.Fatalf("copies made %d extra requests", requests.Load()-3)
	}
	var failedFile domain.IdentificationFile
	var failedLookup uuid.UUID
	for _, tc := range []struct {
		name      string
		duration  int
		operation string
		state     domain.IdentificationState
	}{
		{"failed", 183, "failed", domain.IdentificationFailed},
		{"empty", 184, "succeeded", domain.IdentificationReady},
	} {
		input := file(t, tc.name+".flac", tc.name, tc.duration)
		queued := identify(t, input, nil, domain.IdentificationPending)
		assertAcoustIDDelivery(t, delivery(t, queued[0].OperationID), tc.operation)
		done := identify(t, input, queued, tc.state)
		if len(done[0].Candidates) != 0 {
			t.Fatalf("%s produced candidates", tc.name)
		}
		if tc.state == domain.IdentificationFailed {
			failedFile, failedLookup = input, queued[0].OperationID
		}
		identify(t, input, done, tc.state)
	}
	// An accepted payload must not let a copy bypass a live refresh.
	session.stop()
	refresh, err := session.fetch.StartAcoustIDLookup(ctx, copies[0].WorkID, true)
	if err != nil {
		t.Fatal(err)
	}
	identify(t, copies[1], pending[1], domain.IdentificationReady)
	waiting := identify(t, copies[1], nil, domain.IdentificationPending)
	if waiting[0].OperationID != refresh.ID {
		t.Fatalf("copy bypassed refresh: %+v", waiting)
	}

	// Another group can finish even with a refresh pending.
	empty := file(t, "empty-copy.flac", "empty", 184)
	identify(t, empty, nil, domain.IdentificationReady)
	if _, err := session.client.JobCancel(ctx, *refresh.RiverJobID); err != nil {
		t.Fatal(err)
	}
	stopped := identify(t, copies[1], waiting, domain.IdentificationCancelled)
	identify(t, copies[1], stopped, domain.IdentificationCancelled)

	if requests.Load() != 5 {
		t.Fatalf("unexpected requests before concurrent admissions: %d", requests.Load())
	}

	assertLookups := func(t *testing.T, op *persistence.Operation, wantOps int, wantRequests int32) {
		t.Helper()
		if op == nil || op.ProviderSourceID == nil || op.ProviderCacheKey == nil {
			t.Fatal("AcoustID lookup has no provider or cache key")
		}
		got := countScanDispatchRows(t, ctx, db, `SELECT count(*) FROM operation
			WHERE kind='provider_acoustid_lookup' AND provider_source_id=? AND provider_cache_key=?`,
			*op.ProviderSourceID, *op.ProviderCacheKey)
		if got != wantOps || requests.Load() != wantRequests {
			t.Fatalf("operations=%d requests=%d, want %d and %d", got, requests.Load(), wantOps, wantRequests)
		}
	}
	t.Run("mixed admission", func(t *testing.T) {
		before := requests.Load()
		input := file(t, "mixed.flac", "mixed", 186)
		var direct *persistence.Operation
		var results []domain.IdentificationResult
		var directErr, groupErr error
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			direct, directErr = session.fetch.StartAcoustIDLookup(ctx, input.WorkID, false)
		})
		wg.Go(func() {
			<-start
			results, groupErr = session.fetch.IdentifyGroup(ctx, []domain.IdentificationFile{input}, nil)
		})
		close(start)
		wg.Wait()
		if directErr != nil || groupErr != nil || direct == nil || len(results) != 1 || results[0].State != domain.IdentificationPending ||
			results[0].OperationID != direct.ID {
			t.Fatalf("mixed admission: direct=%v group=%+v errors=%v, %v", direct, results, directErr, groupErr)
		}
		// Also cover the ordering where Identify won admission, regardless of scheduling.
		again, err := session.fetch.StartAcoustIDLookup(ctx, input.WorkID, false)
		if err != nil || again == nil || again.ID != direct.ID {
			t.Fatalf("direct admission did not join the pending Identify operation: %v", err)
		}
		session = startLookupSession(t, ctx, db, server)
		defer session.stop()
		assertAcoustIDDelivery(t, direct, "succeeded")
		identify(t, input, results, domain.IdentificationReady)
		assertLookups(t, direct, 1, before+1)
	})

	t.Run("lost first copy", func(t *testing.T) {
		first := file(t, "lost.flac", "pair", 189)
		second := file(t, "remaining.flac", "pair", 189)
		owner := identify(t, first, nil, domain.IdentificationPending)
		joined := identify(t, second, nil, domain.IdentificationPending)
		if owner[0].OperationID != joined[0].OperationID {
			t.Fatal("second copy did not join the first")
		}
		if _, err := db.ExecContext(ctx, `UPDATE source_analysis_work SET current_location_id=NULL,invalidated_at=now() WHERE id=?`, first.WorkID); err != nil {
			t.Fatal(err)
		}
		before := requests.Load()
		session = startLookupSession(t, ctx, db, server)
		defer session.stop()
		assertAcoustIDDelivery(t, delivery(t, owner[0].OperationID), "failed")
		replacement := identify(t, second, joined, domain.IdentificationPending)
		if replacement[0].OperationID == owner[0].OperationID {
			t.Fatal("remaining copy retained obsolete delivery")
		}
		assertAcoustIDDelivery(t, delivery(t, replacement[0].OperationID), "succeeded")
		identify(t, second, replacement, domain.IdentificationReady)
		if requests.Load() != before+1 {
			t.Fatalf("copy takeover made %d requests", requests.Load()-before)
		}
	})

	assertConflict := func(t *testing.T, op *persistence.Operation, err error) {
		t.Helper()
		if op != nil || err == nil || !strings.Contains(err.Error(), "AcoustID lookup is already active") {
			t.Fatalf("expected an explicit active lookup conflict, got operation=%t, err=%v", op != nil, err)
		}
	}
	t.Run("retry while another lookup is pending", func(t *testing.T) {
		// The failed delivery above is A. A new group has already queued B for the same key.
		before := requests.Load()
		pending := identify(t, failedFile, nil, domain.IdentificationPending)
		active := delivery(t, pending[0].OperationID)
		retried, err := service.NewOperationsWithRiver(session.repo, session.client).Retry(ctx, failedLookup)
		assertConflict(t, retried, err)
		assertOperationState(t, ctx, session.repo, failedLookup, "failed")
		assertOperationState(t, ctx, session.repo, active.ID, "queued")
		assertLookups(t, active, 2, before)
		session = startLookupSession(t, ctx, db, server)
		defer session.stop()
		assertAcoustIDDelivery(t, active, "failed")
		assertLookups(t, active, 2, before+1)
	})

	t.Run("refresh conflicts with cached lookup", func(t *testing.T) {
		// The empty response is accepted and shared by both copies.
		before := requests.Load()
		ordinary, err := session.fetch.StartAcoustIDLookup(ctx, empty.WorkID, false)
		if err != nil {
			t.Fatal(err)
		}
		conflict, err := session.fetch.StartAcoustIDLookup(ctx, empty.WorkID, true)
		assertConflict(t, conflict, err)
		assertLookups(t, ordinary, 2, before)
		session = startLookupSession(t, ctx, db, server)
		defer session.stop()
		assertAcoustIDDelivery(t, ordinary, "succeeded")
		assertLookups(t, ordinary, 2, before)
		explicit, err := session.fetch.StartAcoustIDLookup(ctx, empty.WorkID, true)
		if err != nil || explicit == nil || explicit.ID == ordinary.ID || !explicit.ProviderExplicitRefresh {
			t.Fatalf("explicit refresh after cache reuse: %v", err)
		}
		assertAcoustIDDelivery(t, explicit, "succeeded")
		assertLookups(t, explicit, 3, before+1)
	})

	t.Run("changed fingerprint duration", func(t *testing.T) {
		input := file(t, "duration.flac", "duration", 187)
		first := identify(t, input, nil, domain.IdentificationPending)
		sibling := file(t, "unchanged.flac", "duration", 187)
		joined := identify(t, sibling, nil, domain.IdentificationPending)
		old := delivery(t, first[0].OperationID)
		if joined[0].OperationID != old.ID {
			t.Fatal("sibling did not join initial delivery")
		}
		if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET success_fingerprint_result_id=?
			WHERE work_id=? AND step='fingerprint'`, insertFingerprint(t, 188), input.WorkID); err != nil {
			t.Fatal(err)
		}
		next := identify(t, input, first, domain.IdentificationPending)
		current := delivery(t, next[0].OperationID)
		if old.ID == current.ID || old.ProviderCacheKey == nil || current.ProviderCacheKey == nil || *old.ProviderCacheKey == *current.ProviderCacheKey {
			t.Fatal("changed duration retained the pending lookup or its cache key")
		}
		for len(durations) > 0 {
			<-durations
		}
		before := requests.Load()
		session = startLookupSession(t, ctx, db, server)
		defer session.stop()
		// River may settle either delivery first. Waiting for one ID would discard the other event.
		waiting := map[int64]bool{*old.RiverJobID: true, *current.RiverJobID: true}
		for len(waiting) > 0 {
			select {
			case event, ok := <-session.events:
				if !ok {
					t.Fatal("delivery subscription closed")
				}
				if event != nil && event.Job != nil {
					delete(waiting, event.Job.ID)
				}
			case <-ctx.Done():
				t.Fatalf("missing deliveries %v: %v", waiting, ctx.Err())
			}
		}
		assertOperationState(t, ctx, session.repo, old.ID, "failed")
		assertOperationState(t, ctx, session.repo, current.ID, "succeeded")
		if requests.Load() != before+1 || len(durations) != 1 || <-durations != "188" {
			t.Fatal("expected only the current fingerprint duration at the provider")
		}
		identify(t, input, next, domain.IdentificationReady)
		// Retry rebinds the old operation to 188. The sibling still needs 187.
		rebound, err := service.NewOperationsWithRiver(session.repo, session.client).Retry(ctx, old.ID)
		if err != nil {
			t.Fatal(err)
		}
		assertAcoustIDDelivery(t, rebound, "succeeded")
		if rebound.ProviderCacheKey == nil || *rebound.ProviderCacheKey != *current.ProviderCacheKey {
			t.Fatal("retry did not bind to the new request")
		}
		deleteLookupHistory(t, ctx, session.repo, rebound.ID)
		replacement := identify(t, sibling, joined, domain.IdentificationPending)
		recovered := delivery(t, replacement[0].OperationID)
		if recovered.ProviderCacheKey == nil || *recovered.ProviderCacheKey != *old.ProviderCacheKey {
			t.Fatal("sibling did not resume original request")
		}
		assertAcoustIDDelivery(t, recovered, "succeeded")
		assertLookups(t, recovered, 1, before+2)
		identify(t, sibling, replacement, domain.IdentificationReady)
		if requests.Load() != before+2 || len(durations) != 1 || <-durations != "187" {
			t.Fatal("retry lost the other copy or repeated the accepted request")
		}
	})

	beforeSkip := requests.Load()
	// Simulate a legacy verification proof with the same revision and both keys.
	current, err := registry.ReadAcoustIDCredentials(ctx)
	if err != nil || !current.Ready() {
		t.Fatal("expected a verified pair before removing its proof")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM app_setting WHERE setting_name='acoustid_keys_verified'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES('acoustid_application_key_verified','true')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value='true'`); err != nil {
		t.Fatal(err)
	}
	disabled := file(t, "disabled.flac", "disabled", 185)
	if _, err := cache.BeginAcoustIDRefresh(ctx, *reused.ProviderSourceID, *reused.ProviderCacheKey, current.Revision); err == nil {
		t.Fatal("refresh reserved with legacy verification")
	}
	identify(t, disabled, nil, domain.IdentificationSkipped)
	identify(t, copies[0], nil, domain.IdentificationReady)
	if op, err := session.fetch.StartAcoustIDLookup(ctx, disabled.WorkID, false); err == nil || op != nil {
		t.Fatal("uncached lookup admitted with legacy verification")
	}
	if op, err := service.NewOperationsWithRiver(session.repo, session.client).Retry(ctx, failedLookup); err == nil || op != nil {
		t.Fatal("uncached retry admitted with legacy verification")
	}
	assertOperationState(t, ctx, session.repo, failedLookup, "failed")
	if err := registry.DeleteAcoustIDApplicationKey(ctx); err != nil {
		t.Fatal(err)
	}
	skipped := identify(t, disabled, nil, domain.IdentificationSkipped)
	if skipped[0].OperationID != uuid.Nil || requests.Load() != beforeSkip {
		t.Fatalf("unexpected Identify delivery: %+v, requests=%d", skipped, requests.Load())
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='not_requested',success_reuse_origin=NULL,
		success_fingerprint_result_id=NULL WHERE work_id=? AND step='fingerprint'`, disabled.WorkID); err != nil {
		t.Fatal(err)
	}
	if _, err := session.fetch.IdentifyGroup(ctx, []domain.IdentificationFile{disabled}, nil); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("Identify without local fingerprint: %v", err)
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

func TestProviderFetchWorkerCompletesArtistDiscographyPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	repo := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	artistID := "33333333-3333-4333-8333-333333333333"
	releaseID := "44444444-4444-4444-8444-444444444444"
	// Roll back the list replacement once, after its only page was accepted.
	// Recovery must consume the complete checkpoint without a second HTTP call.
	if _, err := db.ExecContext(ctx, `CREATE SEQUENCE discography_completions;
		CREATE FUNCTION fail_first_completion() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('discography_completions')=1 THEN RAISE EXCEPTION 'fixture rollback'; END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER inject_completion_rollback BEFORE INSERT ON provider_artist_discography
		FOR EACH ROW EXECUTE FUNCTION fail_first_completion()`); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	var artistRequests atomic.Int32
	started := make(chan struct{}, 1)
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
			operation, err := fetch.PrepareOperation(ctx, "artist_discography", artistID, 0, 100, false)
			if err == nil {
				args := service.ProviderFetchOperationArgs{OperationID: operation.ID, Discography: true}
				operation, err = repo.StartOrReuseActiveProviderOperation(ctx, operation, client, args)
			}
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
	snapshot, err := cache.ReadArtistDiscography(ctx, persistence.ArtistDiscographyKey{
		ProviderSourceID: *completed.ProviderSourceID, ConfigurationIdentity: *completed.ProviderConfigurationIdentity, ArtistMBID: artistID,
	})
	if err != nil || snapshot == nil || len(snapshot.ReleaseKeys) != 1 || snapshot.ReleaseKeys[0] != releaseID {
		t.Fatalf("completed artist discography = %+v, %v; want release %s", snapshot, err, releaseID)
	}
	var recovered bool
	if err := db.NewRaw(`SELECT last_value=2 AND NOT EXISTS (
		SELECT FROM artist_discography_checkpoint WHERE owner_kind='operation' AND owner_id=?)
		FROM discography_completions`, first.ID).Scan(ctx, &recovered); err != nil || !recovered || requests.Load() != 1 {
		t.Fatalf("discography HTTP requests=%d recovered=%v err=%v", requests.Load(), recovered, err)
	}
}
