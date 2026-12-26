//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/jobfixture"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type manualPickerSearchRiverInserter struct {
	client       persistence.RiverInserter
	beforeInsert func()
}

func (inserter *manualPickerSearchRiverInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, options *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if inserter.client == nil {
		return nil, fmt.Errorf("manual picker search River client is not ready")
	}
	if inserter.beforeInsert != nil {
		inserter.beforeInsert()
	}
	return inserter.client.InsertTx(ctx, tx, args, options)
}

type interruptedPickerRepository struct {
	*persistence.SetupManagerRepository
	interrupt error
}

func (r interruptedPickerRepository) TransitionProviderOperationForDeliveryWithMatchingWake(ctx context.Context, id uuid.UUID, attempt int, jobID, epoch int64, client persistence.RiverInserter, transition func(*persistence.Operation) error) (bool, error) {
	return r.SetupManagerRepository.TransitionProviderOperationForDeliveryWithMatchingWake(ctx, id, attempt, jobID, epoch, client, func(op *persistence.Operation) error {
		if err := transition(op); err != nil {
			return err
		}
		if op.State == "succeeded" {
			return r.interrupt
		}
		return nil
	})
}

type unavailablePickerSettings struct {
	*persistence.SettingsRepository
}

func (unavailablePickerSettings) GetMusicBrainzConfigValues(context.Context) (map[string]string, error) {
	return nil, errors.New("synthetic configuration read failure")
}

func TestManualPickerSearchWorkerFreezesAcceptedArtistResultsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	fixture := newIncomingMatchFixture(t, ctx, db)

	artistA := uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	artistB := uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	responseA := []byte(fmt.Sprintf(`{"created":"2026-01-02T03:04:05Z","count":2,"offset":0,"artists":[{"id":%q,"name":"Artist A","sort-name":"Artist A","type":"Person","score":100},{"id":%q,"name":"Artist B","sort-name":"Artist B","type":"Group","score":91}]}`, artistA.String(), artistB.String()))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/ws/2/artist/" || request.URL.Query().Get("query") != "artist" {
			t.Errorf("provider request URL = %s, want artist search query", request.URL.String())
		}
		if requests.Add(1) == 1 {
			http.Error(w, "synthetic search failure", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(responseA)
	}))
	defer server.Close()

	repository := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	endpoint := server.URL + "/ws/2"
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	group := fixture.group
	riverInserter := &manualPickerSearchRiverInserter{}
	operations := service.NewOperationsWithRiver(repository, riverInserter)
	factory := service.NewProviderFactory(registry, nil, nil, server.Client(), nil)
	fetch := service.NewProviderFetchService(registry, factory, cache)
	worker := jobs.NewProviderFetchWorker(fetch, operations)
	client, listenerPool, err := jobfixture.PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
		river.AddWorker(workers, jobs.NewProviderArtistCardWorker(fetch))
	})
	if err != nil {
		t.Fatalf("prepare provider worker: %v", err)
	}
	t.Cleanup(listenerPool.Close)
	riverInserter.client = client
	fetch.WithDurableOperations(repository, client)
	searches := service.NewManualPickerSearchService(repository, fetch, client)
	requestID := uuid.New()
	start := func() (*persistence.Operation, error) {
		return searches.Start(ctx, group.ID, requestID, group.Revision, "artist_search", "artist", 0, 2)
	}
	queued := func(op *persistence.Operation, err error) *persistence.Operation {
		t.Helper()
		if err != nil || op == nil || op.State != "queued" || op.RiverJobID == nil || op.Attempt != 1 {
			t.Fatalf("admit manual artist search: operation=%+v err=%v; want enqueued first attempt", op, err)
		}
		return op
	}
	deliver := func(w *jobs.ProviderFetchWorker, op *persistence.Operation, attempt int) error {
		if _, err := db.NewRaw(`UPDATE river_job SET state='running', attempt=? WHERE id=?`, attempt, *op.RiverJobID).Exec(ctx); err != nil {
			return err
		}
		return w.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: attempt},
			Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
		})
	}

	dismiss := func(id uuid.UUID, wantRequests int32) {
		t.Helper()
		failed, err := repository.GetOperation(ctx, id)
		if err != nil || failed == nil || failed.State != "failed" || requests.Load() != wantRequests {
			t.Fatalf("search: operation=%+v requests=%d err=%v; want failed", failed, requests.Load(), err)
		}
		if err := repository.DismissOperation(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.GetOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("failed picker history still present: %v", err)
		}
		if _, err := repository.ReadOperationCompletionReceipt(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("dismissed failure must have no completion receipt: %v", err)
		}
		if result, err := searches.Result(ctx, group.ID, id); err != nil || result != nil {
			t.Fatalf("dismissed failure exposed a page: %+v err=%v", result, err)
		}
		if _, err := searches.Start(ctx, group.ID, requestID, group.Revision, "artist_search", "other", 0, 2); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("changed query reused dismissed request: %v", err)
		}
	}

	first := queued(start())
	if err := deliver(worker, first, 1); err != nil {
		t.Fatal(err)
	}
	dismiss(first.ID, 1)
	// Start a competing admission while the first holds the request lock.
	var concurrent *persistence.Operation
	var concurrentErr error
	var retries sync.WaitGroup
	competing := service.NewManualPickerSearchService(repository, fetch, &manualPickerSearchRiverInserter{
		client: client,
		beforeInsert: func() {
			retries.Go(func() { concurrent, concurrentErr = start() })
			awaitAnyPostgresLockWait(t, ctx, db)
		},
	})
	retried, retryErr := competing.Start(ctx, group.ID, requestID, group.Revision, "artist_search", "artist", 0, 2)
	retries.Wait()
	operation := queued(retried, retryErr)
	other := queued(concurrent, concurrentErr)
	if other.ID != operation.ID || *other.RiverJobID != *operation.RiverJobID {
		t.Fatalf("concurrent retries created distinct operations or deliveries: %+v and %+v", operation, other)
	}
	if operation.ID == first.ID || *operation.RiverJobID == *first.RiverJobID {
		t.Fatalf("retry reused dismissed operation or delivery: %+v", operation)
	}
	// Lose the worker after the page commits but before success commits.
	interrupt := errors.New("synthetic interruption after capture")
	interrupted := service.NewOperationsWithRiver(interruptedPickerRepository{repository, interrupt}, riverInserter)
	if err := deliver(jobs.NewProviderFetchWorker(fetch, interrupted), operation, 1); !errors.Is(err, interrupt) {
		t.Fatalf("interrupt picker success: %v", err)
	}
	running, err := repository.GetOperation(ctx, operation.ID)
	if err != nil || running == nil || running.State != "running" {
		t.Fatalf("interrupted picker: %+v err=%v", running, err)
	}
	captured, err := cache.HasCapturedManualPickerSearchResult(ctx, persistence.ProviderDeliveryFence{
		OperationID: running.ID, Attempt: running.Attempt, RiverJobID: *operation.RiverJobID, ExecutionEpoch: running.ProviderExecutionEpoch,
	})
	if err != nil || !captured {
		t.Fatalf("page before redelivery: captured=%t err=%v", captured, err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, operation.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	unavailable := settings.New(unavailablePickerSettings{persistence.NewSettingsRepository(db)}, nil)
	redelivery := service.NewProviderFetchService(unavailable, factory, cache).WithDurableOperations(repository, client)
	if err := deliver(jobs.NewProviderFetchWorker(redelivery, operations), operation, 2); err != nil {
		t.Fatal(err)
	}
	dismiss(operation.ID, 2)

	previous := operation
	operation = queued(start())
	if operation.ID == previous.ID || *operation.RiverJobID == *previous.RiverJobID {
		t.Fatalf("captured page retry reused dismissed operation or delivery: %+v", operation)
	}
	if result, err := searches.Result(ctx, group.ID, operation.ID); err != nil || result != nil {
		t.Fatalf("queued retry exposed a page: %+v err=%v", result, err)
	}
	if err := deliver(worker, operation, 1); err != nil {
		t.Fatal(err)
	}
	completed, err := repository.GetOperation(ctx, operation.ID)
	if err != nil || completed == nil || completed.State != "succeeded" || completed.Stage != "provider_result_reused" {
		t.Fatalf("manual artist search operation = %+v err=%v; want captured page reuse", completed, err)
	}
	if requests.Load() != 2 {
		t.Fatalf("provider HTTP requests = %d; want one failure and one success", requests.Load())
	}

	frozen, err := repository.GetManualPickerSearchResult(ctx, group.ID, operation.ID)
	if err != nil || frozen == nil {
		t.Fatalf("read frozen manual artist search result: result=%+v err=%v", frozen, err)
	}
	view, err := searches.Result(ctx, group.ID, operation.ID)
	if err != nil || view == nil || view.Kind != "artist_search" || view.Payload.Count != 2 || view.Payload.Offset != 0 || view.Payload.Artists == nil {
		t.Fatalf("read manual artist page: result=%+v err=%v", view, err)
	}
	artists := *view.Payload.Artists
	if len(artists) != 2 || artists[0].ID != artistA.String() || artists[0].Name != "Artist A" ||
		artists[1].ID != artistB.String() || artists[1].Name != "Artist B" {
		t.Fatalf("manual artist page = %+v; want both provider candidates", artists)
	}
	serialized, err := json.Marshal(frozen.Payload)
	if err != nil {
		t.Fatalf("serialize frozen provider payload: %v", err)
	}
	digest := sha256.Sum256(serialized)
	if fmt.Sprintf("%x", digest) != frozen.PayloadSHA256 {
		t.Fatalf("frozen payload digest = %s; want %x for serialized payload", frozen.PayloadSHA256, digest)
	}

	cacheKey := "artist-search:0:2:artist"
	source, err := cache.ResolveMusicBrainzSource(ctx, endpoint, config.Identity)
	if err != nil {
		t.Fatalf("resolve configured MusicBrainz source: %v", err)
	}
	payloadB := json.RawMessage(`{"created":"2026-01-02T03:04:05Z","count":1,"offset":0,"artists":[{"id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","name":"Replacement Artist","sort-name":"Replacement Artist","type":"Person","score":88}]}`)
	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: config.Identity, CacheKey: cacheKey},
		FetchedAt: time.Now().UTC(), Payload: payloadB,
	}); err != nil {
		t.Fatalf("accept later artist search response B: %v", err)
	}
	current, err := cache.GetCurrentCachedResponse(ctx, source.ID, cacheKey, config.Identity)
	if err != nil || current != nil {
		t.Fatalf("shared search cache response = %+v err=%v; want absent", current, err)
	}
	if err := repository.DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.GetOperation(ctx, operation.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("picker history still present: %v", err)
	}
	searches = service.NewManualPickerSearchService(persistence.NewSetupManagerRepository(db), fetch, client)
	replay, err := searches.Start(ctx, group.ID, requestID, group.Revision, "artist_search", "artist", 0, 2)
	if err != nil || replay == nil || replay.ID != operation.ID || replay.State != "succeeded" || requests.Load() != 2 {
		t.Fatalf("repeat picker request: %+v requests=%d err=%v", replay, requests.Load(), err)
	}
	if _, err := searches.Start(ctx, group.ID, requestID, group.Revision, "artist_search", "artist", 1, 2); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("changed page reused request: %v", err)
	}
	stillFrozen, err := repository.GetManualPickerSearchResult(ctx, group.ID, operation.ID)
	if err != nil || stillFrozen == nil || stillFrozen.PayloadSHA256 != frozen.PayloadSHA256 || string(stillFrozen.Payload) != string(frozen.Payload) {
		t.Fatalf("manual result changed after later search: result=%+v err=%v", stillFrozen, err)
	}
	replayedView, err := searches.Result(ctx, group.ID, operation.ID)
	if err != nil || !reflect.DeepEqual(replayedView, view) {
		t.Fatalf("manual picker page changed after replay: result=%+v err=%v", replayedView, err)
	}
	wrongGroup, err := repository.GetManualPickerSearchResult(ctx, uuid.New(), operation.ID)
	if err != nil || wrongGroup != nil {
		t.Fatalf("wrong-group manual search result = %+v err=%v; want not found", wrongGroup, err)
	}

	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL+"/changed"); err != nil {
		t.Fatal(err)
	}
	if result, err := searches.Result(ctx, group.ID, operation.ID); err != nil || result != nil {
		t.Fatalf("rotated picker result: %+v err=%v", result, err)
	}
	if _, err := searches.Start(ctx, group.ID, requestID, group.Revision, "artist_search", "artist", 0, 2); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("rotated picker replay: %v", err)
	}
}
