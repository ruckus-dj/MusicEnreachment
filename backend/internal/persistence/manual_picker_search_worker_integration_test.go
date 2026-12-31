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
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/jobfixture"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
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

type manualRefreshRepository struct {
	*persistence.SetupManagerRepository
	once  sync.Once
	first chan persistence.MusicBrainzTTLAdmission
}

func (r *manualRefreshRepository) AdmitMusicBrainzTTL(
	ctx context.Context, op *persistence.Operation, client persistence.RiverInserter, args river.JobArgs,
	ttl time.Duration, now time.Time, priority int,
) (persistence.MusicBrainzTTLAdmission, error) {
	result, err := r.SetupManagerRepository.AdmitMusicBrainzTTL(ctx, op, client, args, ttl, now, priority)
	if err == nil {
		r.once.Do(func() { r.first <- result })
	}
	return result, err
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
	mbid, nativeTrack, nativeRecording := uuid.New(), uuid.New(), uuid.New()
	otherMBID, otherTrack := uuid.New(), uuid.New()
	var lookups atomic.Int32
	beforeReply := make(chan func(), 1)
	var response atomic.Value
	response.Store("Album")
	const releasePage = `{"created":"2026-01-02T03:04:05Z","count":2,"offset":0,"releases":[
		{"id":"ABCDEF01-2345-4678-9ABC-DEF012345678","title":"Album","score":0},
		{"id":"abcdef01-2345-4678-9abc-def012345679","title":"Album"}]}`
	var pickerCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/ws/2/release/":
			if request.URL.Query().Get("offset") == "0" && request.URL.Query().Get("limit") == "2" {
				pickerCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, releasePage)
				return
			}
			if request.URL.Query().Get("offset") != "2" || request.URL.Query().Get("limit") != "1" {
				t.Errorf("catalog page: %s", request.URL)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"created":"2026-01-02T03:04:05Z","count":3,"offset":2,"releases":[{"id":%q,"title":"Album","score":100}]}`, mbid)
			return
		case "/ws/2/release/" + mbid.String(), "/ws/2/release/" + otherMBID.String():
			id, track, title := otherMBID, otherTrack, "Edition B"
			if request.URL.Path == "/ws/2/release/"+mbid.String() {
				lookups.Add(1)
				select {
				case change := <-beforeReply:
					change()
				default:
				}
				id, track, title = mbid, nativeTrack, response.Load().(string)
				if title == "missing" {
					http.NotFound(w, request)
					return
				}
				if title == "redirect" {
					http.Redirect(w, request, "/ws/2/release/"+otherMBID.String(), http.StatusMovedPermanently)
					return
				}
			}
			cover := ""
			if title == "cover" {
				title, cover = "Album", `"cover-art-archive":{"front":true},`
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{%s"id":%q,"title":%q,"artist-credit":[],"media":[{"position":1,"track-count":1,"track-offset":0,
				"tracks":[{"id":%q,"title":"Song","number":"1","position":1,"recording":{"id":%q,"title":"Song"}}]}]}`, cover, id, title, track, nativeRecording)
			return
		}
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
		river.AddWorker(workers, jobs.NewLibraryEditionArtworkWorker(nil))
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
		var maxAttempts int
		if err := db.NewRaw(`UPDATE river_job SET state='running', attempt=? WHERE id=? RETURNING max_attempts`, attempt, *op.RiverJobID).Scan(ctx, &maxAttempts); err != nil {
			return err
		}
		return w.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: attempt, MaxAttempts: maxAttempts},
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
	fence := persistence.ProviderDeliveryFence{
		OperationID: running.ID, Attempt: running.Attempt, RiverJobID: *operation.RiverJobID, ExecutionEpoch: running.ProviderExecutionEpoch,
	}
	captured, err := cache.ReadManualPickerDelivery(ctx, fence)
	if err != nil || !captured.Captured || !captured.Registered || !captured.Incoming {
		t.Fatalf("page before redelivery: captured=%+v err=%v", captured, err)
	}
	// A historical mismatched receipt is neither reusable nor a cache miss
	// that authorizes a new HTTP request.
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search SET page_offset=1 WHERE request_id=?`, requestID); err != nil {
		t.Fatal(err)
	}
	if ok, err := cache.ReadManualPickerDelivery(ctx, fence); err == nil || ok.Captured {
		t.Fatalf("wrong page on recovery: captured=%+v err=%v", ok, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search SET page_offset=0 WHERE request_id=?`, requestID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload='{"count":1,"offset":0,"artists":[]}'::jsonb WHERE request_id=?`, requestID); err != nil {
		t.Fatal(err)
	}
	if ok, err := cache.ReadManualPickerDelivery(ctx, fence); err == nil || ok.Captured {
		t.Fatalf("inconsistent empty page on recovery: captured=%+v err=%v", ok, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload=(?::jsonb #- '{artists,1}') WHERE request_id=?`, string(responseA), requestID); err != nil {
		t.Fatal(err)
	}
	if ok, err := cache.ReadManualPickerDelivery(ctx, fence); err == nil || ok.Captured {
		t.Fatalf("short search page on recovery: captured=%+v err=%v", ok, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload=jsonb_set(?::jsonb,'{artists,1,id}',to_jsonb(?::text)) WHERE request_id=?`,
		string(responseA), uuid.Nil.String(), requestID); err != nil {
		t.Fatal(err)
	}
	if ok, err := cache.ReadManualPickerDelivery(ctx, fence); err == nil || ok.Captured {
		t.Fatalf("zero artist on recovery: captured=%+v err=%v", ok, err)
	}
	for _, edit := range []string{
		`{"id":"AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA","name":"Other"}`,
		`{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":" "}`,
	} {
		if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload=jsonb_set(?::jsonb,'{artists,1}',?::jsonb) WHERE request_id=?`,
			string(responseA), edit, requestID); err != nil {
			t.Fatal(err)
		}
		if result, err := cache.ReadManualPickerDelivery(ctx, fence); err == nil || result.Captured {
			t.Fatalf("invalid artist recovered: %+v %v", result, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload=?::jsonb WHERE request_id=?`, string(responseA), requestID); err != nil {
		t.Fatal(err)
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
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload=payload || '{"error":"failed"}'::jsonb WHERE request_id=?`, requestID); err != nil {
		t.Fatal(err)
	}
	if invalid, err := searches.Result(ctx, group.ID, operation.ID); err != nil || invalid != nil {
		t.Fatalf("exposed error envelope: result=%v err=%v", invalid, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload=payload-'error' WHERE request_id=?`, requestID); err != nil {
		t.Fatal(err)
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

	// Exercise the real frozen page and HTTP projection together. A historical
	// unreadable page must not become a successful replay or start a new search.
	pickerRequest := uuid.New()
	pick := func() (*persistence.Operation, error) {
		return searches.Start(ctx, group.ID, pickerRequest, group.Revision, "release_search", "Album", 0, 2)
	}
	picker := queued(pick())
	if err := deliver(worker, picker, 1); err != nil {
		t.Fatal(err)
	}
	handler := api.HandlerWithDependencies(api.Dependencies{ManualPickerSearch: searches})
	get := func() *httptest.ResponseRecorder {
		out := httptest.NewRecorder()
		path := "/incoming-groups/" + group.ID.String() + "/manual-search/" + picker.ID.String()
		handler.ServeHTTP(out, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		return out
	}
	out := get()
	var decoded service.ManualPickerPageResult
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &decoded) != nil ||
		decoded.Payload.Releases == nil || len(*decoded.Payload.Releases) != 2 || decoded.Payload.Count != 2 || decoded.Payload.Offset != 0 {
		t.Fatalf("missing release picker page: %d %s", out.Code, out.Body)
	}
	cards := *decoded.Payload.Releases
	if cards[0].ID != "abcdef01-2345-4678-9abc-def012345678" || cards[0].Title != "Album" || cards[0].Score == nil || *cards[0].Score != 0 ||
		cards[1].ID != "abcdef01-2345-4678-9abc-def012345679" || cards[1].Title != "Album" || cards[1].Score != nil {
		t.Fatalf("unexpected release cards: %+v", cards)
	}
	for _, edit := range []string{
		`{"id":"abcdef01-2345-4678-9abc-def012345678","title":"Other"}`,
		`{"id":"abcdef01-2345-4678-9abc-def012345679","title":" \ufeff "}`,
		`{"id":"abcdef01-2345-0678-9abc-def012345679","title":"Album"}`,
	} {
		if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload=jsonb_set(?::jsonb,'{releases,1}',?::jsonb) WHERE request_id=?`,
			releasePage, edit, pickerRequest); err != nil {
			t.Fatal(err)
		}
		if got := get(); got.Code != http.StatusNotFound {
			t.Fatalf("invalid picker page: %d", got.Code)
		}
		if _, err := pick(); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("replayed invalid release page: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET payload=?::jsonb WHERE request_id=?`, releasePage, pickerRequest); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.Code != http.StatusOK || got.Body.String() != out.Body.String() || pickerCalls.Load() != 1 {
		t.Fatalf("release replay status=%d requests=%d", got.Code, pickerCalls.Load())
	}

	// Library and incoming searches share the durable picker tables. Use two
	// published albums so the release digest alone excludes the other reader.
	release, foreign, position := uuid.New(), uuid.New(), uuid.New()
	for id, pos := range map[uuid.UUID]uuid.UUID{release: position, foreign: uuid.New()} {
		artist, track := uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO local_artist(id,name) VALUES (?,'Artist');
			INSERT INTO local_release(id,title) VALUES (?,'Album');
			INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?);
			INSERT INTO local_track(id,title) VALUES (?,'Song');
			INSERT INTO release_medium(release_id,medium) VALUES (?,0);
			INSERT INTO release_track(id,release_id,track_id,medium,position) VALUES (?,?,?,0,0);`+
			testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,
				epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
				SELECT source_sha256,id,?,output_epoch,?,?, '{}','{}','{}','{}',1,now()
				FROM fixture_probe CROSS JOIN publication_namespace_state`,
			artist, id, id, artist, track, id, pos, id, track, pos, uuid.New(), id.String()+".flac"); err != nil {
			t.Fatal(err)
		}
	}
	library := persistence.NewLibraryRepository(db).WithCatalogMatchLocal(func(tx bun.Tx) *persistence.LocalProviderRepository {
		return persistence.NewLocalProviderRepository(tx, local.NewRepository(tx))
	})
	match := service.NewLibraryReleaseRematch(library, fetch, registry)
	catalog := service.NewLocalProviderCatalog(persistence.NewLocalProviderRepository(db, local.NewRepository(db)), nil)
	recording, err := catalog.Create(ctx, "recording", service.LocalProviderItem{Title: "Song"})
	if err != nil {
		t.Fatal(err)
	}
	localAlbum, err := catalog.Create(ctx, "release", service.LocalProviderItem{
		Title: "Album", ReleaseGroupTitle: "Album", Tracks: []service.LocalProviderTrack{{RecordingID: recording.ID}},
	})
	if err != nil || len(localAlbum.Tracks) != 1 {
		t.Fatalf("local fixture: %+v %v", localAlbum, err)
	}
	query := service.CatalogMatchSearch{Provider: "local", Query: " Album ", Limit: 1}
	hits, err := match.SearchCatalogMatch(ctx, release, query)
	if err != nil || hits.OperationID != nil || hits.Page == nil || hits.Page.Total != 1 || len(hits.Page.Items) != 1 || hits.Page.Items[0].ID != localAlbum.ID {
		t.Fatalf("local search: %+v %v", hits.Page, err)
	}
	selection := service.CatalogMatchLookup{Provider: "local", Selected: hits.Page.Items[0].ID.String()}
	found, err := match.LookupCatalogMatch(ctx, release, selection)
	if err != nil || found.OperationID != nil || found.Edition == nil || found.Edition.ID != localAlbum.ID || found.Edition.EditionID != localAlbum.ID {
		t.Fatalf("local lookup: %+v %v", found.Edition, err)
	}
	// This CURRENT has no analysis, accepted pair or origin. An explicit
	// choice resolves only the weak-pair blocker, never the missing proof.
	draft := persistence.CatalogMatchIntent{ReleaseID: release, Provider: "local", EditionID: found.Edition.EditionID}
	pair := persistence.CatalogMatchPair{PositionID: position, ProviderTrackID: localAlbum.Tracks[0].ID}
	explicit := pair
	explicit.Explicit = true
	for code, pairs := range map[string][]persistence.CatalogMatchPair{
		"explicit_required":   {pair},
		"missing_proof":       {explicit},
		"incomplete_coverage": {},
	} {
		draft.Pairs = pairs
		preview, err := match.PreviewCatalogMatch(ctx, draft)
		if err != nil || len(preview.Positions) != 1 || len(preview.Token) != 64 {
			t.Fatalf("draft %+v: %+v %v", draft, preview, err)
		}
		p := preview.Positions[0]
		if p.PositionID != position || !p.OriginUnknown || p.Current != nil || p.RecordingBound || p.Comparison != "unknown" ||
			p.Effects != (persistence.CatalogMatchEffects{Tags: "blocked", Path: "blocked", File: "blocked"}) ||
			!slices.Contains(preview.Blockers, persistence.CatalogMatchBlocker{PositionID: position, Code: code}) ||
			(code == "incomplete_coverage" && p.After != nil) {
			t.Fatalf("draft %+v: %+v", draft, preview)
		}
		if code == "missing_proof" && (!p.Explicit || !p.Weak || p.After == nil || p.After.ProviderTrackID != pair.ProviderTrackID ||
			p.ProposedRecording == nil || p.ProposedRecording.ID != recording.ID || p.ProposedRecording.Namespace != "local" ||
			slices.Contains(preview.Blockers, persistence.CatalogMatchBlocker{PositionID: position, Code: "explicit_required"})) {
			t.Fatalf("explicit Local pair: %+v", preview)
		}
	}
	if err := repository.SetCatalogPolicy(ctx, "local", 20, false); err != nil {
		t.Fatal(err)
	}
	if _, err := match.SearchCatalogMatch(ctx, release, query); !errors.Is(err, persistence.ErrCatalogDisabled) {
		t.Fatalf("disabled local search: %v", err)
	}
	if _, err := match.LookupCatalogMatch(ctx, release, selection); !errors.Is(err, persistence.ErrCatalogDisabled) {
		t.Fatalf("disabled local lookup: %v", err)
	}

	query.Provider, query.Offset = "musicbrainz", 2
	deliverMatch := func(start service.CatalogMatchStart, err error) uuid.UUID {
		t.Helper()
		if err != nil || start.OperationID == nil || start.Page != nil || start.Edition != nil {
			t.Fatalf("catalog admission: %+v %v", start, err)
		}
		op := queued(repository.GetOperation(ctx, *start.OperationID))
		if err := deliver(worker, op, 1); err != nil {
			t.Fatal(err)
		}
		return op.ID
	}
	searchID := deliverMatch(match.SearchCatalogMatch(ctx, release, query))
	page, err := match.CatalogMatchSearchResult(ctx, release, searchID)
	if err != nil || page.Provider != query.Provider || page.Offset != 2 || page.Limit != 1 || page.Total != 3 || len(page.Items) != 1 || page.Items[0].ID != mbid {
		t.Fatalf("catalog page: %+v %v", page, err)
	}
	if _, err := match.CatalogMatchSearchResult(ctx, foreign, searchID); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("foreign page: %v", err)
	}
	selection = service.CatalogMatchLookup{Provider: query.Provider, Selected: uuid.NewString(), SearchOperationID: &searchID}
	if _, err := match.LookupCatalogMatch(ctx, release, selection); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("outside page: %v", err)
	}
	selection.Selected = mbid.String()
	if _, err := match.LookupCatalogMatch(ctx, foreign, selection); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("foreign selection: %v", err)
	}
	lookupID := deliverMatch(match.LookupCatalogMatch(ctx, release, selection))
	var internal uuid.UUID
	if err := db.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, source.ProviderID, mbid.String()).Scan(ctx, &internal); err != nil {
		t.Fatal(err)
	}
	want := persistence.CatalogMatchEdition{Provider: query.Provider, ID: mbid, EditionID: internal}
	if got, err := match.CatalogMatchLookupResult(ctx, release, lookupID); err != nil || got != want || internal == mbid {
		t.Fatalf("lookup: %+v %v, want %+v", got, err, want)
	}
	if _, err := match.CatalogMatchLookupResult(ctx, foreign, lookupID); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("foreign lookup: %v", err)
	}
	match = service.NewLibraryReleaseRematch(persistence.NewLibraryRepository(db), fetch, registry)
	if got, err := match.CatalogMatchSearchResult(ctx, release, searchID); err != nil || !reflect.DeepEqual(got, page) {
		t.Fatalf("reread page: %+v %v", got, err)
	}
	if got, err := match.CatalogMatchLookupResult(ctx, release, lookupID); err != nil || got != want {
		t.Fatalf("reread lookup: %+v %v", got, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE manual_picker_search_result SET accepted_at=now()-interval '100 years' WHERE request_id=?`, searchID); err != nil {
		t.Fatal(err)
	}
	if _, err := match.LookupCatalogMatch(ctx, release, selection); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("expired page: %v", err)
	}
	selection.SearchOperationID = nil
	selection.Selected = "https://other.invalid/release/" + mbid.String()
	if _, err := match.LookupCatalogMatch(ctx, release, selection); !errors.Is(err, persistence.ErrCatalogMatchInvalid) {
		t.Fatalf("foreign URL: %v", err)
	}
	selection.Selected = server.URL + "/release/" + mbid.String()
	// A configuration rotation at the same endpoint leaves checked_at
	// intact. Missing selection proof cannot authorize another HTTP call.
	setProof := func(identity string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE provider_response_cache SET accepted_configuration_identity=?
			WHERE provider_source_id=? AND cache_key=?`, identity, source.ID, "release-lookup:"+mbid.String()); err != nil {
			t.Fatal(err)
		}
	}
	setProof(uuid.NewString())
	priorCalls := lookups.Load()
	unproven := deliverMatch(match.LookupCatalogMatch(ctx, release, selection))
	if _, err := match.CatalogMatchLookupResult(ctx, release, unproven); !errors.Is(err, persistence.ErrCatalogMatchBlocked) ||
		lookups.Load() != priorCalls {
		t.Fatalf("fresh unproven lookup: %v, calls %d -> %d", err, priorCalls, lookups.Load())
	}
	setProof(config.Identity)
	direct := deliverMatch(match.LookupCatalogMatch(ctx, release, selection))
	if got, err := match.CatalogMatchLookupResult(ctx, release, direct); err != nil || got != want {
		t.Fatalf("direct release URL: %+v %v", got, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=now()-interval '100 years'
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, mbid.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := match.CatalogMatchLookupResult(ctx, release, direct); !errors.Is(err, persistence.ErrCatalogMatchBlocked) {
		t.Fatalf("expired lookup: %v", err)
	}

	// Exercise the real retirement receipt and the worker's separate response
	// and terminal transactions. A release-only fixture cannot prove rollback
	// of a CURRENT delta or distinguish a saved map from historical provenance.
	write := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func(album, key uuid.UUID) uuid.UUID {
		t.Helper()
		return deliverMatch(match.LookupCatalogMatch(ctx, album, service.CatalogMatchLookup{
			Provider: "musicbrainz", Selected: key.String(),
		}))
	}
	b, err := match.CatalogMatchLookupResult(ctx, release, lookup(release, otherMBID))
	if err != nil || b.ID != otherMBID {
		t.Fatalf("edition B: %+v %v", b, err)
	}
	album, pos, track, rec, artist := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var aTrack, bTrack, providerRecording uuid.UUID
	if err := db.NewRaw(`SELECT a.id,b.id,a.recording_id FROM provider_release_track a
		JOIN provider_release_track b ON b.recording_id=a.recording_id WHERE a.release_id=? AND b.release_id=?`,
		internal, b.EditionID).Scan(ctx, &aTrack, &bTrack, &providerRecording); err != nil {
		t.Fatal(err)
	}
	write(`INSERT INTO local_artist(id,name) VALUES (?,'Artist');
		INSERT INTO local_release(id,title) VALUES (?,'Album');
		INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'Artist');
		INSERT INTO local_recording(id,title) VALUES (?,'Song');
		INSERT INTO local_track(id,title) VALUES (?,'Song');
		INSERT INTO release_medium(release_id,medium) VALUES (?,0);
		INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,0)`,
		artist, album, album, artist, rec, track, album, pos, album, track, rec)
	write(testpostgres.ManualBindingSQL("release", 1), source.ProviderID, internal, album)
	write(testpostgres.ManualBindingSQL("track", 1), source.ProviderID, aTrack, track)
	write(testpostgres.ManualBindingSQL("recording", 1), source.ProviderID, providerRecording, rec)
	write(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
		VALUES (?,?,'release',?,'not_found',now(),1,1)`, source.ID, config.Identity, mbid)
	testpostgres.SeedCatalogRevisions(t, db)
	match = service.NewLibraryReleaseRematch(library.WithArtistPhotoJobs(client), fetch, registry)
	legacy := persistence.LibraryReleaseRematchIntent{
		LocalID: album, OldMBID: mbid, TargetMBID: otherMBID,
		Assignments: []persistence.LibraryReleaseRematchAssignment{{PositionID: pos, TargetTrackID: bTrack}},
	}
	beforePublication, err := match.Preview(ctx, legacy)
	if err != nil {
		t.Fatal(err)
	}
	receiptID := uuid.New()
	if err := match.Confirm(ctx, legacy, persistence.LibraryReleaseRematchConfirmation{
		RequestID: receiptID, PreviewDigest: beforePublication,
	}); err != nil {
		t.Fatal(err)
	}
	// The unpublished rematch leaves a binding check waiting for CURRENT.
	var binding persistence.PendingPublicationUpdate
	if err := db.NewRaw(`SELECT output_epoch,position_id,requested_generation AS observed_generation
		FROM publication_reconciliation_request JOIN publication_namespace_state USING(output_epoch)
		WHERE position_id=? AND requires_current AND requested_generation>reconciled_generation`, pos).Scan(ctx, &binding); err != nil {
		t.Fatalf("latent rematch request: %v", err)
	}
	if err := persistence.NewSetupManagerRepository(db).SetMetadataEdition(ctx, album, uuid.Nil, b.EditionID, source.ProviderID); err != nil {
		t.Fatal(err)
	}
	write(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,
		epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at,
		metadata_provider_id,metadata_release_id,metadata_track_id)
		SELECT source_sha256,id,?,output_epoch,?,'album/Song.flac',
			'{"version":1,"identity":{"size_bytes":10,"mtime":20,"sha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}',
			'{"version":1,"facts":{"stream_index":0,"codec":"flac","lossless":true,"container":"flac","supported_source_container":true}}',
			'{"version":1,"tags":{"ALBUM":["Edition B"]}}','{"version":1,"cover":{"state":"absent"},"lyrics":{"state":"absent"}}',
			1,now(),?,?,? FROM fixture_probe CROSS JOIN publication_namespace_state`,
		pos, uuid.New(), source.ProviderID, b.EditionID, bTrack)

	// Settle only that generation against installed B, before any lookup can add work.
	snapshot, err := repository.ReadPublicationReconciliationSnapshot(ctx, binding)
	if err != nil || snapshot == nil || snapshot.ReleaseID != album || snapshot.MetadataGuard != nil ||
		snapshot.ProviderDelta != nil || len(snapshot.DirtyScopes) != 1 || snapshot.DirtyScopes[0].Scope != "binding_change" ||
		snapshot.DirtyScopes[0].Generation != binding.ObservedGeneration ||
		snapshot.CurrentDecision.Action != persistence.BindingCheckedWithoutAutomaticAction {
		t.Fatalf("rematch binding check: %+v %v", snapshot, err)
	}
	if ack, err := repository.AcknowledgePublicationReconciliationNoop(ctx, binding, snapshot.CurrentDecision.Noop); err != nil || !ack {
		t.Fatalf("acknowledge rematch binding check: %t %v", ack, err)
	}

	expire := func() {
		t.Helper()
		write(`UPDATE provider_source_entity SET last_successful_check_at=now()-interval '100 years'
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, mbid.String())
	}
	version := func() (int64, time.Time) {
		t.Helper()
		var revision int64
		var checked time.Time
		if err := db.NewRaw(`SELECT content_revision,last_successful_check_at FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, mbid.String()).
			Scan(ctx, &revision, &checked); err != nil {
			t.Fatal(err)
		}
		return revision, checked
	}
	cache.SetPublicationMatchingScorer(func(persistence.IncomingGroupingCapture, persistence.PublicationProviderTagContext) (*float64, error) {
		t.Error("unchanged release layout triggered publication scoring")
		return nil, nil
	})
	initial, expired := version()
	if got, err := match.CatalogMatchLookupResult(ctx, album, lookup(album, mbid)); err != nil || got != want {
		t.Fatalf("safe detached return of A: %+v %v", got, err)
	}
	if revision, checked := version(); revision != initial || !checked.After(expired) {
		t.Fatalf("equal response: revision %d -> %d, checked %v -> %v", initial, revision, expired, checked)
	}
	command := func(edition, member uuid.UUID) persistence.CatalogMatchConfirmation {
		t.Helper()
		intent := persistence.CatalogMatchIntent{ReleaseID: album, Provider: "musicbrainz", EditionID: edition,
			Pairs: []persistence.CatalogMatchPair{{PositionID: pos, ProviderTrackID: member, Explicit: true}}}
		p, err := match.PreviewCatalogMatch(ctx, intent)
		if err != nil || len(p.Blockers) != 0 || !p.NeedsApproval || len(p.Positions) != 1 || p.Positions[0].Pending {
			t.Fatalf("manual correction: %+v %v", p, err)
		}
		return persistence.CatalogMatchConfirmation{CatalogMatchIntent: intent, RequestID: uuid.New(), Token: p.Token, AcceptManual: true}
	}
	correct := func(edition, member uuid.UUID) {
		t.Helper()
		if saved, err := match.ConfirmCatalogMatch(ctx, command(edition, member)); err != nil || saved.Changed != 1 {
			t.Fatalf("correct to %s: %+v %v", edition, saved, err)
		}
	}
	correct(internal, aTrack)
	write(`INSERT INTO app_setting(setting_name,setting_value) VALUES (?,'album/{TRACK_NAME}.{EXT}'),(?,'false')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`,
		settings.PublicationPathTemplateKey, settings.LRCLIBEnabledKey)
	repository.SetMetadataSourcePlanner(func(_ context.Context, _ persistence.MetadataSourceOutput,
		_ *persistence.LibraryFirstPublicationContext, plan *persistence.PublicationProviderTagRefresh,
	) ([]persistence.PublicationNamespaceNode, error) {
		return []persistence.PublicationNamespaceNode{{NodeKind: "file", RelativePath: plan.TargetRelativePath}}, nil
	})
	pin, err := repository.PreviewMetadataSource(ctx, persistence.MetadataSourceIntent{ReleaseID: album, ProviderReleaseID: internal})
	if err != nil || len(pin.Blockers) != 0 || len(pin.FileDiff) != 1 || pin.FileDiff[0].PositionID != pos ||
		!slices.Equal(pin.FileDiff[0].Tags["ALBUM"].After, []string{"Album"}) {
		t.Fatalf("choose A: %+v %v", pin, err)
	}
	accepted, err := repository.ConfirmMetadataSource(ctx, uuid.New(), pin.Intent, pin.Token, true)
	if err != nil || accepted.Queued != 1 {
		t.Fatalf("pin A: %+v %v", accepted, err)
	}
	// Model settlement of this switch only. No filesystem worker runs here.
	tags := make(map[string][]string)
	for key, change := range pin.FileDiff[0].Tags {
		if len(change.After) != 0 {
			tags[key] = change.After
		}
	}
	installed, err := json.Marshal(tags)
	if err != nil {
		t.Fatal(err)
	}
	write(`DELETE FROM metadata_source_guard WHERE position_id=? AND request_id=?;
		DELETE FROM publication_reconciliation_dirty_scope WHERE position_id=? AND scope='musicbrainz_metadata';
		UPDATE publication_reconciliation_request SET reconciled_generation=requested_generation WHERE position_id=?;
		UPDATE track_publication SET generation=?,metadata_release_id=?,metadata_track_id=?,relative_path=?,
			actual_metadata=jsonb_set(actual_metadata,'{tags}',?::jsonb) WHERE position_id=?`,
		pos, accepted.RequestID, pos, pos, uuid.New(), internal, aTrack, pin.FileDiff[0].AfterPath, string(installed), pos)
	// Reservation may advance the attempted generation. Accepted evidence,
	// ownership, pending work and the installed file must remain identical.
	readState := func() (string, error) {
		var value string
		err := db.NewRaw(`SELECT jsonb_build_array(e,c.accepted_generation,c.payload,r.title,l.matching_review,
			b.provider_release_id,t.provider_track_id,m,d,p,
			(SELECT to_jsonb(s) FROM catalog_search_schedule s WHERE s.release_id=l.id AND s.code='musicbrainz'),
			(SELECT jsonb_agg(q) FROM publication_reconciliation_request q WHERE q.position_id=p.position_id),
			(SELECT jsonb_agg(s ORDER BY s.scope) FROM publication_reconciliation_dirty_scope s WHERE s.position_id=p.position_id),
			(SELECT jsonb_agg(x ORDER BY x.provider_cache_key) FROM provider_musicbrainz_ttl_cooldown x WHERE x.provider_source_id=e.provider_source_id),
			(SELECT jsonb_agg(x ORDER BY x.mbid) FROM musicbrainz_lookup_issue x WHERE x.provider_source_id=e.provider_source_id),
			(SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=e.provider_id),
			(SELECT count(*) FROM provider_source_entity_change WHERE provider_source_id=e.provider_source_id))::text
			FROM provider_source_entity e JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id
				AND c.cache_key='release-lookup:'||e.provider_key
			JOIN provider_release r ON r.provider_id=e.provider_id AND r.provider_key=e.provider_key
			JOIN local_release l ON l.id=?
			JOIN provider_local_release b ON b.local_release_id=l.id AND b.provider_id=e.provider_id
			JOIN provider_local_track t ON t.local_track_id=? AND t.provider_id=e.provider_id
			JOIN metadata_edition m ON m.release_id=l.id AND m.position_id IS NULL
			LEFT JOIN metadata_edition_track d ON d.decision_id=m.decision_id
			JOIN track_publication p ON p.position_id=?
			WHERE e.provider_source_id=? AND e.entity_kind='release' AND e.provider_key=?`,
			album, track, pos, source.ID, mbid.String()).Scan(ctx, &value)
		return value, err
	}
	state := func() string {
		t.Helper()
		value, err := readState()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	required := func(title, action string) persistence.CatalogMatchRefreshRequest {
		t.Helper()
		response.Store(title)
		before, calls := state(), lookups.Load()
		id := lookup(album, mbid)
		var rejected bool
		if err := db.NewRaw(`SELECT state='succeeded' AND stage=? AND provider_result_epoch IS NULL
			AND provider_result_kind IS NULL AND NOT provider_explicit_refresh FROM operation WHERE id=?`,
			persistence.CatalogMatchRefreshRequiredStage, id).Scan(ctx, &rejected); err != nil || !rejected ||
			lookups.Load() != calls+1 || state() != before {
			t.Fatalf("lookup %s changed accepted state or acknowledged response: %v %v", title, rejected, err)
		}
		a, err := match.CatalogMatchRefreshAction(ctx, album, id)
		if err != nil || a.Action != action || a.Reason == "" || a.EditionID != internal || a.MBID != mbid ||
			(a.Warning != "") != (action != "unavailable") || (a.RefreshToken != "") != (action != "unavailable") {
			t.Fatalf("refresh action: %+v %v", a, err)
		}
		return persistence.CatalogMatchRefreshRequest{RequestID: uuid.New(), LookupOperationID: id, RefreshToken: a.RefreshToken}
	}
	cleanup := func(id uuid.UUID) {
		t.Helper()
		before := state()
		if err := repository.DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.GetOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) || state() != before {
			t.Fatalf("cleanup retained operation %s or changed accepted state: %v", id, err)
		}
	}
	refresh := func(r persistence.CatalogMatchRefreshRequest, authority string, saved bool) {
		t.Helper()
		calls := lookups.Load()
		start, err := match.RefreshCatalogMatch(ctx, album, r)
		if err != nil || start.OperationID == nil {
			t.Fatalf("admit refresh: %+v %v", start, err)
		}
		id := *start.OperationID
		op := queued(repository.GetOperation(ctx, id))
		var proof struct {
			MBID    uuid.UUID                             `json:"mbid"`
			Refresh persistence.CatalogMatchRefreshIntent `json:"catalog_match_refresh"`
		}
		if err := json.Unmarshal(op.InputSnapshot, &proof); err != nil || proof.MBID != mbid ||
			proof.Refresh.Authority != authority || proof.Refresh.CatalogMatchRefreshRequest != r ||
			proof.Refresh.ReleaseID != album || proof.Refresh.EditionID != internal || !op.ProviderExplicitRefresh ||
			op.ProviderSourceID == nil || *op.ProviderSourceID != source.ID ||
			op.ProviderConfigurationIdentity == nil || *op.ProviderConfigurationIdentity != config.Identity ||
			authority == "standard" && (proof.Refresh.OutputEpoch != binding.OutputEpoch || proof.Refresh.OwnerRevision <= 0) {
			t.Fatalf("durable refresh proof: %s %v", op.InputSnapshot, err)
		}
		// The standard cases still share a live lookup. Each accepted
		// command has its own lookup that can expire before delivery.
		if authority == "accepted" {
			cleanup(r.LookupOperationID)
			fresh := r
			fresh.RequestID = uuid.New()
			if denied, err := match.RefreshCatalogMatch(ctx, album, fresh); !errors.Is(err, persistence.ErrCatalogMatchStale) ||
				denied.OperationID != nil {
				t.Fatalf("admitted cleaned lookup: %+v %v", denied, err)
			}
		}
		if saved {
			if err := deliver(jobs.NewProviderFetchWorker(fetch, interrupted), op, 1); !errors.Is(err, interrupt) {
				t.Fatalf("interrupt after refresh ACK: %v", err)
			}
			running, err := repository.GetOperation(ctx, id)
			if err != nil || running.State != "running" || running.ProviderResultEpoch == nil ||
				*running.ProviderResultEpoch != running.ProviderExecutionEpoch {
				t.Fatalf("missing committed response: %+v %v", running, err)
			}
			before := state()
			write(`UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, id)
			if _, claimed, err := repository.ClaimProviderOperationDelivery(ctx, id, op.Attempt, *op.RiverJobID); err != nil || claimed {
				t.Fatalf("expired lease replaced acknowledged delivery: claimed=%t err=%v", claimed, err)
			}
			write(`UPDATE river_job SET state='discarded', finalized_at=now()
				WHERE id=? AND state='running' AND attempt=1 AND max_attempts=1`, *op.RiverJobID)
			changed, err := repository.RecoverTerminalMusicBrainzTTL(ctx, op.RiverJobID)
			if err != nil || len(changed) != 1 || changed[0] != id {
				t.Fatalf("recover discarded refresh: %v %v", changed, err)
			}
			recovered, err := repository.GetOperation(ctx, id)
			if err != nil || recovered.State != "succeeded" || recovered.Stage != "provider_response_saved" ||
				recovered.ProviderExecutionEpoch != running.ProviderExecutionEpoch ||
				recovered.ProviderResultRevision != running.ProviderResultRevision || state() != before {
				t.Fatalf("recovery lost ACK or repeated refresh: %+v %v", recovered, err)
			}
		} else if err := deliver(worker, op, 1); err != nil {
			t.Fatal(err)
		}
		if authority == "standard" {
			replay, err := match.RefreshCatalogMatch(ctx, album, r)
			if err != nil || replay.OperationID == nil || *replay.OperationID != id {
				t.Fatalf("replayed refresh: %+v %v", replay, err)
			}
			var current int64
			if err := db.NewRaw(`SELECT revision FROM catalog_edge_revision WHERE scope='provider_release' AND owner_id=?`,
				internal).Scan(ctx, &current); err != nil || current != proof.Refresh.OwnerRevision {
				t.Fatalf("refresh moved its owner revision: %d -> %d %v", proof.Refresh.OwnerRevision, current, err)
			}
		}
		status, err := match.CatalogMatchRefreshStatus(ctx, album, r.RequestID)
		if err != nil || status.OperationID != id || status.LookupOperationID != r.LookupOperationID ||
			status.RequestID != r.RequestID || status.MBID != mbid || status.EditionID != internal ||
			status.Result != "preview_required" || status.ResponseSaved != saved || status.State != "succeeded" ||
			saved && lookups.Load() != calls+1 || !saved && lookups.Load() != calls {
			t.Fatalf("refresh recovery: %+v %v, calls %d -> %d", status, err, calls, lookups.Load())
		}
		if authority != "accepted" {
			return
		}
		cleanup(id)
		before, calls := state(), lookups.Load()
		var jobsBefore, jobsAfter int
		if err := db.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &jobsBefore); err != nil {
			t.Fatal(err)
		}
		if got, err := match.CatalogMatchRefreshStatus(ctx, album, r.RequestID); err != nil || got != status {
			t.Fatalf("cleaned refresh status: %+v want %+v %v", got, status, err)
		}
		if replay, err := match.RefreshCatalogMatch(ctx, album, r); err != nil || !reflect.DeepEqual(replay, start) {
			t.Fatalf("cleaned refresh replay: %+v want %+v %v", replay, start, err)
		}
		if _, err := match.CatalogMatchRefreshStatus(ctx, foreign, r.RequestID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("foreign refresh status: %v", err)
		}
		for _, change := range []struct {
			release uuid.UUID
			lookup  uuid.UUID
			token   string
		}{
			{foreign, r.LookupOperationID, r.RefreshToken},
			{album, uuid.New(), r.RefreshToken},
			{album, r.LookupOperationID, fmt.Sprintf("%064x", 0)},
		} {
			other := r
			other.LookupOperationID, other.RefreshToken = change.lookup, change.token
			if denied, err := match.RefreshCatalogMatch(ctx, change.release, other); !errors.Is(err, persistence.ErrCatalogMatchRequest) ||
				denied.OperationID != nil {
				t.Fatalf("changed refresh intent for release %s, lookup %s: %+v %v", change.release, change.lookup, denied, err)
			}
		}
		if err := db.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &jobsAfter); err != nil || jobsAfter != jobsBefore ||
			lookups.Load() != calls || state() != before {
			t.Fatalf("refresh replay repeated work: jobs %d -> %d, calls %d -> %d, err=%v", jobsBefore, jobsAfter, calls, lookups.Load(), err)
		}
		if _, err := repository.GetOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("refresh replay recreated operation: %v", err)
		}
	}
	expire()
	live := required("redirect", "standard")
	write(`UPDATE provider_local_release SET method='automatic',decision_origin='matching' WHERE provider_release_id=?;
		INSERT INTO catalog_search_schedule(release_id,code,edition_event,edition_id,edition_source_id,edition_configuration,edition_revision)
		VALUES (?,'musicbrainz',?,?,?,?,?)`, internal, album, uuid.New(), internal, source.ID, config.Identity, initial)
	required("cover", "standard")
	write(`DELETE FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz';
		UPDATE provider_local_release SET method='manual',decision_origin=NULL WHERE provider_release_id=?`, album, internal)
	// Reuse the rejected lookup, but obtain a new proof after each reservation.
	standard := func() persistence.CatalogMatchRefreshRequest {
		t.Helper()
		a, err := match.CatalogMatchRefreshAction(ctx, album, live.LookupOperationID)
		if err != nil || a.Action != "standard" || a.RefreshToken == "" {
			t.Fatalf("renew live proof: %+v %v", a, err)
		}
		return persistence.CatalogMatchRefreshRequest{RequestID: uuid.New(), LookupOperationID: live.LookupOperationID, RefreshToken: a.RefreshToken}
	}
	admit := func(r persistence.CatalogMatchRefreshRequest) *persistence.Operation {
		t.Helper()
		start, err := match.RefreshCatalogMatch(ctx, album, r)
		if err != nil || start.OperationID == nil {
			t.Fatalf("admit standard: %+v %v", start, err)
		}
		return queued(repository.GetOperation(ctx, *start.OperationID))
	}
	ttl, err := fetch.PrepareOperation(ctx, "release_lookup", mbid.String(), 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	ttl.InputSnapshot = []byte(fmt.Sprintf(`{"schema_version":1,"mbid":%q,"ttl_refresh":true}`, mbid))
	background := func() persistence.MusicBrainzTTLAdmission {
		t.Helper()
		result, err := repository.AdmitMusicBrainzTTL(ctx, ttl, client,
			service.MusicBrainzTTLBackgroundArgs{OperationID: ttl.ID}, time.Hour, time.Now(), 4)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	// The same due work must still be admissible after the explicit job
	// terminates without an ACK. Only the owner revision records an ABA.
	const advanceOwner = `UPDATE catalog_edge_revision SET revision=nextval('catalog_edge_revision_seq')
		WHERE scope='provider_release' AND owner_id=?`
	oldLive := standard()
	write(advanceOwner, internal)
	if _, err := match.RefreshCatalogMatch(ctx, album, oldLive); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("admitted previous owner revision: %v", err)
	}
	preWire := standard()
	liveOp := admit(preWire)
	if deferred := background(); deferred.Status != persistence.MusicBrainzTTLDeferred || deferred.Operation != nil {
		t.Fatalf("TTL joined explicit refresh: %+v", deferred)
	}
	// Advance the sweep clock so B is also due. The active key cannot
	// consume the sweep budget or hide a later unrelated candidate.
	due := func(active bool) {
		t.Helper()
		rows, err := repository.ListMusicBrainzTTLDue(ctx, source.ID, config.Identity, time.Hour, time.Now().Add(2*time.Hour), 32)
		var aDue, bDue bool
		for _, row := range rows {
			if row.Kind == "release" {
				aDue = aDue || row.MBID == mbid.String()
				bDue = bDue || row.MBID == otherMBID.String()
			}
		}
		if err != nil || aDue == active || !bDue {
			t.Fatalf("TTL sweep with active=%t: %+v %v", active, rows, err)
		}
	}
	due(true)
	write(advanceOwner, internal)
	beforeWire, wireCalls := state(), lookups.Load()
	if err := deliver(worker, liveOp, 1); err != nil {
		t.Fatal(err)
	}
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, preWire.RequestID); err != nil ||
		status.Stage != "catalog_match_stale" || status.Result != "stale" || status.ResponseSaved ||
		state() != beforeWire || lookups.Load() != wireCalls {
		t.Fatalf("obsolete owner reached wire: %+v %v", status, err)
	}
	busy := func(r persistence.CatalogMatchRefreshRequest, active *persistence.Operation) {
		t.Helper()
		start, err := match.RefreshCatalogMatch(ctx, album, r)
		if !errors.Is(err, persistence.ErrCatalogMatchBusy) || start.OperationID != nil {
			t.Fatalf("joined independent work %s: %+v %v", active.ID, start, err)
		}
		if _, err := match.CatalogMatchRefreshStatus(ctx, album, r.RequestID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("busy request acquired an operation: %v", err)
		}
	}
	due(false)
	waiting := standard()
	resumed := background()
	if resumed.Status != persistence.MusicBrainzTTLAdmitted || resumed.Operation == nil || resumed.Operation.ID != ttl.ID {
		t.Fatalf("lost deferred TTL: %+v", resumed)
	}
	busy(waiting, resumed.Operation)
	var unpromoted bool
	if err := db.NewRaw(`SELECT priority=4 AND kind=? FROM river_job WHERE id=?`,
		persistence.MusicBrainzTTLBackgroundJobKind, *resumed.Operation.RiverJobID).Scan(ctx, &unpromoted); err != nil || !unpromoted {
		t.Fatalf("promoted competing TTL: %v", err)
	}
	response.Store("Album")
	if err := deliver(worker, resumed.Operation, 1); err != nil {
		t.Fatal(err)
	}
	if ack, err := repository.GetOperation(ctx, ttl.ID); err != nil || ack.State != "succeeded" ||
		ack.ProviderResultEpoch == nil || *ack.ProviderResultEpoch != ack.ProviderExecutionEpoch {
		t.Fatalf("missing independent TTL ACK: %+v %v", ack, err)
	}
	if _, err := match.RefreshCatalogMatch(ctx, album, waiting); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("credited TTL ACK to explicit command: %v", err)
	}
	refresh(standard(), "standard", false)

	// The manual request starts against a fresh card. While deferred it
	// loses the projection, so retry must admit initial acquisition.
	revision, checked := version()
	contender := standard()
	contenderOp := admit(contender)
	manualRepo := &manualRefreshRepository{
		SetupManagerRepository: repository,
		first:                  make(chan persistence.MusicBrainzTTLAdmission, 1),
	}
	manualFetch := service.NewProviderFetchService(registry, factory, cache).WithDurableOperations(manualRepo, client)
	manualCtx, cancelManual := context.WithTimeout(ctx, 5*time.Second)
	defer cancelManual()
	type manualResult struct {
		op  *persistence.Operation
		err error
	}
	manual := make(chan manualResult, 1)
	go func() {
		op, err := manualFetch.StartMusicBrainzReleaseRefresh(manualCtx, album, mbid.String())
		manual <- manualResult{op, err}
	}()
	select {
	case first := <-manualRepo.first:
		if first.Status != persistence.MusicBrainzTTLDeferred || first.Operation != nil {
			t.Fatalf("expected deferred first manual admission: %+v", first)
		}
	case early := <-manual:
		t.Fatalf("manual request joined or bypassed explicit work: %+v %v", early.op, early.err)
	case <-manualCtx.Done():
		t.Fatalf("waiting for first manual admission: %v", manualCtx.Err())
	}
	write(`UPDATE provider_source_entity SET content_revision=NULL,last_successful_check_at=NULL
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, mbid.String())
	wireCalls = lookups.Load()
	if err := deliver(worker, contenderOp, 1); err != nil {
		t.Fatal(err)
	}
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, contender.RequestID); err != nil ||
		status.Result != "stale" || status.ResponseSaved || lookups.Load() != wireCalls {
		t.Fatalf("changed projection reused by explicit refresh: %+v %v", status, err)
	}
	var firstCard *persistence.Operation
	select {
	case resumed := <-manual:
		firstCard = queued(resumed.op, resumed.err)
	case <-manualCtx.Done():
		t.Fatal("manual request did not retry after contention")
	}
	var acquisition struct {
		Initial bool `json:"initial_acquisition"`
		TTL     bool `json:"ttl_refresh"`
	}
	if err := json.Unmarshal(firstCard.InputSnapshot, &acquisition); err != nil || !acquisition.Initial || acquisition.TTL {
		t.Fatalf("missing projection admission: %s %v", firstCard.InputSnapshot, err)
	}
	busy(standard(), firstCard)
	write(`UPDATE provider_source_entity SET content_revision=?,last_successful_check_at=?
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, revision, checked, source.ID, mbid.String())
	wireCalls = lookups.Load()
	if err := deliver(worker, firstCard, 1); err != nil || lookups.Load() != wireCalls {
		t.Fatalf("initial ignored restored card: %v", err)
	}

	expire()
	for _, tc := range []struct {
		reply string
		from  uuid.UUID
		to    uuid.UUID
	}{
		{"redirect", uuid.Nil, uuid.Nil},
		{"Album", mbid, otherMBID},
		{"missing", mbid, otherMBID},
		{"Album", otherMBID, mbid},
		{"missing", otherMBID, mbid},
		{"missing", uuid.Nil, uuid.Nil},
		{"Album", uuid.Nil, uuid.Nil},
		{"Changed after reservation", uuid.Nil, uuid.Nil},
	} {
		if tc.from != uuid.Nil {
			write(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,
				replacement_mbid,observed_at,generation,fetch_order)
				VALUES (?,?,'release',?,'replacement_pending',?,now(),1,1)`, source.ID, config.Identity, tc.from, tc.to)
		}
		r := standard()
		op := admit(r)
		response.Store(tc.reply)
		before, calls := state(), lookups.Load()
		if tc.from == uuid.Nil && tc.reply != "redirect" {
			beforeReply <- func() {
				if _, err := db.ExecContext(ctx, advanceOwner, internal); err != nil {
					t.Errorf("change owner revision during HTTP: %v", err)
				}
			}
		}
		if err := deliver(worker, op, 1); err != nil {
			t.Fatal(err)
		}
		status, err := match.CatalogMatchRefreshStatus(ctx, album, r.RequestID)
		if err != nil || status.Stage != "catalog_match_stale" || status.Result != "stale" || status.ResponseSaved ||
			lookups.Load() != calls+1 || state() != before {
			t.Fatalf("unsafe standard reply %+v: %+v %v", tc, status, err)
		}
		if terminal, err := repository.GetOperation(ctx, op.ID); err != nil || terminal.ProviderResultEpoch != nil ||
			terminal.ProviderResultKind != nil || terminal.State != "failed" {
			t.Fatalf("stale response left a receipt: %+v %v", terminal, err)
		}
		if err := deliver(worker, op, 1); err != nil || lookups.Load() != calls+1 || state() != before {
			t.Fatalf("redelivered stale reply %+v: %v", tc, err)
		}
		if tc.from != uuid.Nil {
			write(`DELETE FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=?`, source.ID, tc.from)
		}
	}
	response.Store("missing")
	missing := standard()
	deliverMatch(match.RefreshCatalogMatch(ctx, album, missing))
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, missing.RequestID); err != nil ||
		status.Result != "failed" || status.Stage != "provider_entity_not_found" || status.ResponseSaved {
		t.Fatalf("current 404: %+v %v", status, err)
	}
	if issue, err := cache.GetMusicBrainzLookupIssue(ctx, source.ID, config.Identity, "release", mbid.String()); err != nil ||
		issue == nil || issue.Status != persistence.MusicBrainzLookupNotFound {
		t.Fatalf("missing current issue: %+v %v", issue, err)
	}
	response.Store("Album")
	equal := standard()
	refresh(equal, "standard", true)
	if rev, _ := version(); rev != initial {
		t.Fatalf("equal refresh changed revision: %d", rev)
	}
	expire()
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, equal.RequestID); err != nil ||
		status.Result != "incomplete" || !status.ResponseSaved {
		t.Fatalf("saved live response masked expiration: %+v %v", status, err)
	}
	response.Store("Live revision")
	refresh(standard(), "standard", true)
	var published bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT FROM publication_reconciliation_dirty_scope
		WHERE position_id=? AND scope='musicbrainz_metadata' AND provider_delta IS NOT NULL)`, pos).Scan(ctx, &published); err != nil || !published {
		t.Fatalf("live change omitted publication: %v", err)
	}
	expire()
	response.Store("Album")
	lastLive := standard()
	refresh(lastLive, "standard", true)
	if rev, _ := version(); rev != initial+2 {
		t.Fatalf("live change and revert revision: %d", rev)
	}
	initial += 2
	// The revert cancels the delta. Settle the now empty generation as
	// the publication worker would before the existing detached-map cases.
	write(`UPDATE publication_reconciliation_request SET reconciled_generation=requested_generation
		WHERE position_id=? AND NOT EXISTS (SELECT FROM publication_reconciliation_dirty_scope WHERE position_id=?)`, pos, pos)
	// Exercise a real A -> B -> A move while the saved cache response
	// remains current. Neither the old ACK nor detached consent for A survives.
	correct(b.EditionID, bTrack)
	detached, err := match.CatalogMatchRefreshAction(ctx, album, live.LookupOperationID)
	if err != nil || detached.Action != "accepted" || detached.RefreshToken == "" {
		t.Fatalf("detached authority: %+v %v", detached, err)
	}
	correct(internal, aTrack)
	fromDetached := persistence.CatalogMatchRefreshRequest{
		RequestID: uuid.New(), LookupOperationID: live.LookupOperationID, RefreshToken: detached.RefreshToken,
	}
	if _, err := match.RefreshCatalogMatch(ctx, album, fromDetached); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("accepted consent transferred to standard: %v", err)
	}
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, lastLive.RequestID); err != nil ||
		status.Result != "stale" || !status.ResponseSaved {
		t.Fatalf("owner ABA restored ACK authority: %+v %v", status, err)
	}
	expire()
	switchOwner := standard()
	correct(b.EditionID, bTrack)
	if _, err := match.RefreshCatalogMatch(ctx, album, switchOwner); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("standard consent transferred to accepted: %v", err)
	}
	lastStatus, err := match.CatalogMatchRefreshStatus(ctx, album, lastLive.RequestID)
	if err != nil || lastStatus.Result != "stale" || !lastStatus.ResponseSaved {
		t.Fatalf("lost live owner after ACK: %+v %v", lastStatus, err)
	}
	cleanup(lastStatus.OperationID)
	if got, err := match.CatalogMatchRefreshStatus(ctx, album, lastLive.RequestID); err != nil || got != lastStatus {
		t.Fatalf("cleaned standard ACK after owner loss: %+v want %+v %v", got, lastStatus, err)
	}
	if replay, err := match.RefreshCatalogMatch(ctx, album, lastLive); err != nil ||
		replay.OperationID == nil || *replay.OperationID != lastStatus.OperationID {
		t.Fatalf("cleaned standard replay: %+v %v", replay, err)
	}
	var retired bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT FROM musicbrainz_manual_release_receipt h
		JOIN provider_local_release l ON l.local_release_id=h.local_release_id AND l.provider_id=h.provider_id
		JOIN metadata_edition m ON m.release_id=h.local_release_id AND m.pinned AND m.admitted
		JOIN metadata_edition_track d ON d.decision_id=m.decision_id AND d.position_id=?
		WHERE h.request_id=? AND h.retired_mbid=? AND h.target_mbid=? AND l.provider_release_id=?
			AND m.provider_release_id=? AND d.provider_track_id=?)`,
		pos, receiptID, mbid, otherMBID, b.EditionID, internal, aTrack).Scan(ctx, &retired); err != nil || !retired {
		t.Fatalf("expected live B and retired pinned A: %v %v", retired, err)
	}
	if _, err := fetch.StartMusicBrainzReleaseRefresh(ctx, album, mbid.String()); !errors.Is(err, persistence.ErrMusicBrainzReleaseBindingChanged) {
		t.Fatalf("standard refresh authorized detached A: %v", err)
	}
	// Even an equal response could validate the destination of a pending merge.
	redirectFrom := uuid.New()
	write(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,
		replacement_mbid,observed_at,generation,fetch_order)
		VALUES (?,?,'release',?,'replacement_pending',?,now(),1,1)`, source.ID, config.Identity, redirectFrom, mbid)
	required("Album", "accepted")
	write(`DELETE FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=?`, source.ID, redirectFrom)
	request := required("Revised", "accepted")
	if _, err := match.CatalogMatchRefreshAction(ctx, foreign, request.LookupOperationID); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("foreign album authorized: %v", err)
	}
	// A later safe, equal response restores freshness. Re-read the action
	// since its witness includes checked_at. Explicit reuse must not fetch.
	response.Store("Album")
	if got, err := match.CatalogMatchLookupResult(ctx, album, lookup(album, mbid)); err != nil || got != want {
		t.Fatalf("equal detached response: %+v %v", got, err)
	}
	if _, err := match.RefreshCatalogMatch(ctx, album, request); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("old freshness witness: %v", err)
	}
	reuse, err := match.CatalogMatchRefreshAction(ctx, album, request.LookupOperationID)
	if err != nil || reuse.Action != "accepted" || reuse.RefreshToken == request.RefreshToken {
		t.Fatalf("renewed action: %+v %v", reuse, err)
	}
	request.RefreshToken = reuse.RefreshToken
	stale := func(old persistence.CatalogMatchConfirmation) persistence.CatalogMatchPreview {
		t.Helper()
		if _, err := match.ConfirmCatalogMatch(ctx, old); !errors.Is(err, persistence.ErrCatalogMatchStale) {
			t.Fatalf("previous manual approval accepted: %v", err)
		}
		p, err := match.PreviewCatalogMatch(ctx, old.CatalogMatchIntent)
		if err != nil || p.Token == old.Token || !p.NeedsApproval || !p.AlbumPinned || len(p.Positions) != 1 ||
			p.Positions[0].After == nil || p.Positions[0].After.ProviderTrackID != aTrack || !p.Positions[0].Explicit {
			t.Fatalf("new preview: %+v %v", p, err)
		}
		return p
	}
	old := command(internal, aTrack)
	beforeReuse := state()
	refresh(request, "accepted", false)
	if p := stale(old); len(p.Blockers) != 0 || state() != beforeReuse {
		t.Fatalf("reuse changed content or pending work: %+v", p)
	}
	old = command(internal, aTrack)
	expire()
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, request.RequestID); err != nil ||
		status.Result != "incomplete" || status.ResponseSaved {
		t.Fatalf("reuse did not recheck current evidence: %+v %v", status, err)
	}
	request = required("Revised", "accepted")
	var baseline int64
	if err := db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
		WHERE position_id=? AND requested_generation=reconciled_generation`, pos).Scan(ctx, &baseline); err != nil {
		t.Fatalf("unexpected work before explicit refresh: %v", err)
	}
	refresh(request, "accepted", true)
	if p := stale(old); !p.Positions[0].Pending || !slices.Contains(p.Blockers,
		persistence.CatalogMatchBlocker{PositionID: pos, Code: "pending_unverified"}) {
		t.Fatalf("new preview ignored M19 work: %+v", p)
	}
	var rawDelta []byte
	var delta persistence.PublicationMusicBrainzDelta
	if err := db.NewRaw(`SELECT d.provider_delta FROM publication_reconciliation_dirty_scope d
		JOIN publication_reconciliation_request q USING(output_epoch,position_id)
		WHERE d.position_id=? AND d.scope='musicbrainz_metadata' AND d.generation=q.requested_generation
			AND q.requested_generation=?`, pos, baseline+1).Scan(ctx, &rawDelta); err != nil {
		t.Fatalf("expected one new M19 generation: %v", err)
	}
	if err := json.Unmarshal(rawDelta, &delta); err != nil ||
		delta.ReleaseKey != mbid.String() || delta.TrackKey != aTrack.String() ||
		!slices.Equal(delta.BeforeTags["ALBUM"], []string{"Album"}) || !slices.Equal(delta.AfterTags["ALBUM"], []string{"Revised"}) {
		t.Fatalf("accepted diff: %+v %v", delta, err)
	}
	if revision, _ := version(); revision != initial+1 {
		t.Fatalf("content revision %d, want %d", revision, initial+1)
	}
	expire()
	// A revert would cancel the existing delta. Its rollback must leave the
	// exact same pending generation and still offer the separate command.
	revert := required("Album", "accepted")
	started, err := match.RefreshCatalogMatch(ctx, album, revert)
	if err != nil || started.OperationID == nil {
		t.Fatalf("admit revert: %+v %v", started, err)
	}
	retry := revert
	retry.RequestID = uuid.New()
	if _, err := match.RefreshCatalogMatch(ctx, album, retry); !errors.Is(err, persistence.ErrCatalogMatchBlocked) {
		t.Fatalf("another request reused active work: %v", err)
	}
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, revert.RequestID); err != nil ||
		status.Result != "pending" || status.OperationID != *started.OperationID {
		t.Fatalf("recover queued request: %+v %v", status, err)
	}
	// Deliberately corrupt and restore only the accepted pair. A normal
	// replacement would change the decision ID and hide the lost-map case.
	restorePair := func() {
		t.Helper()
		write(`INSERT INTO metadata_edition_track(decision_id,release_id,provider_id,provider_release_id,position_id,provider_track_id)
			SELECT decision_id,release_id,provider_id,provider_release_id,?,? FROM metadata_edition
			WHERE release_id=? AND provider_release_id=? AND position_id IS NULL`, pos, aTrack, album, internal)
	}
	const dropPair = `DELETE FROM metadata_edition_track WHERE release_id=? AND position_id=?`
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, request.RequestID); err != nil ||
		status.Result != "incomplete" || !status.ResponseSaved {
		t.Fatalf("expired cleaned ACK before map loss: %+v %v", status, err)
	}
	write(dropPair, album, pos)
	calls, lost := lookups.Load(), state()
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, request.RequestID); err != nil ||
		status.Result != "stale" || !status.ResponseSaved {
		t.Fatalf("cleaned ACK retained authority after map loss: %+v %v", status, err)
	}
	if err := deliver(worker, queued(repository.GetOperation(ctx, *started.OperationID)), 1); err != nil {
		t.Fatal(err)
	}
	if status, err := match.CatalogMatchRefreshStatus(ctx, album, revert.RequestID); err != nil ||
		status.Result != "stale" || status.ResponseSaved || lookups.Load() != calls || state() != lost {
		t.Fatalf("lost map reached provider: %+v %v", status, err)
	}
	restorePair()
	// Keep the lookup used by the final no_accepted_map assertions outside both cleanup windows.
	write(`UPDATE operation SET finished_at=now()+interval '2 hours', updated_at=now()+interval '2 hours'
		WHERE id=?`, revert.LookupOperationID)
	// Hold the HTTP reply until a separate transaction has revoked the
	// authority observed at reservation. Check both acceptance paths.
	loseMap := func(title string) {
		t.Helper()
		r := required(title, "accepted")
		start, err := match.RefreshCatalogMatch(ctx, album, r)
		if err != nil || start.OperationID == nil {
			t.Fatalf("admit %s: %+v %v", title, start, err)
		}
		cleanup(r.LookupOperationID)
		calls := lookups.Load()
		lost := make(chan string, 1)
		beforeReply <- func() {
			var err error
			if title == "redirect" {
				err = repository.SetMetadataEdition(ctx, album, uuid.Nil, b.EditionID)
			} else {
				_, err = db.ExecContext(ctx, dropPair, album, pos)
			}
			if err != nil {
				t.Errorf("revoke accepted map during HTTP: %v", err)
				return
			}
			value, err := readState()
			if err != nil {
				t.Errorf("read revoked map: %v", err)
				return
			}
			lost <- value
		}
		if err := deliver(worker, queued(repository.GetOperation(ctx, *start.OperationID)), 1); err != nil {
			t.Fatal(err)
		}
		select {
		case before := <-lost:
			status, err := match.CatalogMatchRefreshStatus(ctx, album, r.RequestID)
			if err != nil || status.Result != "stale" || status.ResponseSaved || lookups.Load() != calls+1 || state() != before {
				t.Fatalf("accepted %s reply after map loss: %+v %v", title, status, err)
			}
			op, err := repository.GetOperation(ctx, *start.OperationID)
			if err != nil || op.ProviderResultEpoch != nil || op.Stage != "catalog_match_stale" {
				t.Fatalf("unexpected %s receipt after map loss: %+v %v", title, op, err)
			}
		default:
			t.Fatal("refresh did not reach HTTP with an accepted map")
		}
	}
	loseMap("Album")
	restorePair()
	loseMap("redirect")
	// CURRENT and the receipt still name A, but the effective map is B.
	action, err := match.CatalogMatchRefreshAction(ctx, album, revert.LookupOperationID)
	if err != nil || action.Action != "unavailable" || action.Reason != "no_accepted_map" || action.RefreshToken != "" {
		t.Fatalf("historical authority: %+v %v", action, err)
	}
	if _, err := match.RefreshCatalogMatch(ctx, album, retry); !errors.Is(err, persistence.ErrCatalogMatchStale) {
		t.Fatalf("lost map admitted: %v", err)
	}
	write(`UPDATE track_publication SET metadata_release_id=?,metadata_track_id=? WHERE position_id=?`, b.EditionID, bTrack, pos)
	if a, err := match.CatalogMatchRefreshAction(ctx, album, revert.LookupOperationID); err != nil ||
		a.Action != "unavailable" || a.Reason != "no_accepted_map" || a.RefreshToken != "" {
		t.Fatalf("receipt alone authorized refresh: %+v %v", a, err)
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
