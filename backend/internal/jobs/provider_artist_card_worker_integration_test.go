//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type failArtistCardInsert struct {
	persistence.RiverInserter
}

func (client failArtistCardInsert) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if args.Kind() == (persistence.MusicBrainzArtistCardArgs{}).Kind() {
		return nil, errors.New("injected artist card enqueue failure")
	}
	return client.RiverInserter.InsertTx(ctx, tx, args, opts)
}

func TestArtistCardEnqueueRollsBackBrowseProjectionPostgreSQL(t *testing.T) {
	t.Parallel()
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const release = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	var direct atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/ws/2/artist/"+artist {
			direct.Add(1)
			_, _ = w.Write([]byte(`{"id":"` + artist + `","name":"Earlier","sort-name":"Earlier","genres":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"release-count":1,"release-offset":0,"releases":[{"id":"` + release + `","title":"New release"}]}`))
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	factory := service.NewProviderFactory(registry, nil, nil, server.Client(), nil)
	fetch := service.NewProviderFetchService(registry, factory, cache)
	operations := service.NewOperations(repo)
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewProviderFetchWorker(fetch, operations))
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fetch.WithDurableOperations(repo, failArtistCardInsert{client})
	op, err := fetch.StartProviderOperation(ctx, "artist_release_browse", artist, 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := fetch.ExecuteDurableOperation(ctx, operations, op.ID, *op.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertOperationState(t, ctx, repo, op.ID, "failed")
	assertAccepted := func(want bool) {
		t.Helper()
		var releaseAccepted, cardQueued, deliveryRemembered bool
		err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_source_entity WHERE entity_kind='release' AND provider_key=?),
			EXISTS (SELECT 1 FROM river_job WHERE kind=? AND args->>'artist_mbid'=?),
			EXISTS (SELECT 1 FROM provider_artist_card_delivery WHERE artist_mbid=?)`,
			release, (persistence.MusicBrainzArtistCardArgs{}).Kind(), artist, artist).Scan(ctx, &releaseAccepted, &cardQueued, &deliveryRemembered)
		if err != nil || releaseAccepted != want || cardQueued != want || deliveryRemembered != want {
			t.Fatalf("release accepted=%v card queued=%v delivery remembered=%v, want all %v: %v", releaseAccepted, cardQueued, deliveryRemembered, want, err)
		}
	}
	assertAccepted(false)
	fetch.WithDurableOperations(repo, client)
	retry, err := service.NewOperationsWithRiver(repo, client).Retry(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fetch.ExecuteDurableOperation(ctx, operations, retry.ID, *retry.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertOperationState(t, ctx, repo, retry.ID, "succeeded")
	assertAccepted(true)
	var missingID int64
	if err := db.NewRaw(`DELETE FROM river_job WHERE kind=? AND args->>'artist_mbid'=? RETURNING id`,
		(persistence.MusicBrainzArtistCardArgs{}).Kind(), artist).Scan(ctx, &missingID); err != nil {
		t.Fatal(err)
	}
	if err := cache.RecoverProviderArtistCardDeliveries(ctx, failArtistCardInsert{client}, missingID); err == nil {
		t.Fatal("expected recovery insert to fail")
	}
	if err := cache.RecoverProviderArtistCardDeliveries(ctx, client, missingID); err != nil {
		t.Fatal(err)
	}
	var recoveredID int64
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=max_attempts,attempted_at=now()
		WHERE kind=? AND args->>'artist_mbid'=? RETURNING id`, (persistence.MusicBrainzArtistCardArgs{}).Kind(), artist).
		Scan(ctx, &recoveredID); err != nil || recoveredID == missingID {
		t.Fatalf("recover deleted delivery = %d, %v", recoveredID, err)
	}
	next, err := fetch.StartProviderOperation(ctx, "artist_release_browse", artist, 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := fetch.ExecuteDurableOperation(ctx, operations, next.ID, *next.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertOperationState(t, ctx, repo, next.ID, "succeeded")
	var renew bool
	if err := db.NewRaw(`SELECT renew_on_failure FROM provider_artist_card_delivery WHERE river_job_id=?`, recoveredID).Scan(ctx, &renew); err != nil || !renew {
		t.Fatalf("repeat browse during the final attempt renew=%v, err=%v", renew, err)
	}
	// Lose the process after the response was journaled but before applying
	// it. A later reservation must fence out the old body, even on redelivery.
	row, err := client.JobGet(ctx, recoveredID)
	if err != nil {
		t.Fatal(err)
	}
	delivery := func() context.Context {
		t.Helper()
		wire, err := WithMusicBrainzDelivery(ctx, db, client, row)
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := factory.MusicBrainzForConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	wire := musicbrainz.WithTicketReservation(persistence.WithMusicBrainzTickets(delivery()), func(ctx context.Context) error {
		_, err := cache.BeginRefresh(ctx, *op.ProviderSourceID, "artist-lookup:"+artist, config.Identity)
		return err
	})
	if _, err := provider.LookupArtist(wire, artist); err != nil {
		t.Fatal(err)
	}
	newer, err := cache.BeginRefresh(ctx, *op.ProviderSourceID, "artist-lookup:"+artist, config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	err = fetch.ExecuteArtistCard(delivery(), persistence.MusicBrainzArtistCardArgs{
		SourceID: *op.ProviderSourceID, ConfigurationIdentity: config.Identity, ArtistMBID: artist,
	})
	if !errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) || direct.Load() != 1 {
		t.Fatalf("stale replay: err=%v requests=%d", err, direct.Load())
	}
	var untouched bool
	if err := db.NewRaw(`SELECT generation=? AND fetch_order=? AND fetched_at IS NULL
		FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
		newer.Generation, newer.FetchOrder, newer.ProviderSourceID, newer.CacheKey).Scan(ctx, &untouched); err != nil || !untouched {
		t.Fatalf("replay changed newer authority: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, recoveredID); err != nil {
		t.Fatal(err)
	}
	if err := cache.RecoverProviderArtistCardDeliveries(ctx, client, 0); err != nil {
		t.Fatal(err)
	}
	var renewedID int64
	if err := db.NewRaw(`SELECT river_job_id FROM provider_artist_card_delivery WHERE artist_mbid=?`, artist).Scan(ctx, &renewedID); err != nil || renewedID <= recoveredID {
		t.Fatalf("renewed delivery = %d after %d, %v", renewedID, recoveredID, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, renewedID); err != nil {
		t.Fatal(err)
	}
	if err := cache.RecoverProviderArtistCardDeliveries(ctx, client, renewedID); err != nil {
		t.Fatal(err)
	}
	var outstanding int
	if err := db.NewRaw(`SELECT count(*) FROM provider_artist_card_delivery WHERE artist_mbid=?`, artist).Scan(ctx, &outstanding); err != nil || outstanding != 0 {
		t.Fatalf("exhausted delivery with no new demand left %d records: %v", outstanding, err)
	}
}

func TestArtistCardJobDoesNotBlockBrowseAndRetriesPostgreSQL(t *testing.T) {
	t.Parallel()
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var browseCalls, cardCalls atomic.Int32
	var healthy atomic.Bool
	started, unblock := make(chan struct{}), make(chan struct{})
	unblockOnce := sync.OnceFunc(func() { close(unblock) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isArtistCardRequest(t, r, artist) {
			if cardCalls.Add(1) == 1 {
				close(started)
				select {
				case <-unblock:
				case <-r.Context().Done():
					return
				}
			}
			if !healthy.Load() {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"` + artist + `","name":"Artist","sort-name":"Artist","genres":[]}`))
			return
		}
		browseCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"release-count":0,"release-offset":0,"releases":[]}`))
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	var attempts atomic.Int32
	httpClient := *server.Client()
	base := httpClient.Transport
	httpClient.Transport = lookupRetryTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/ws/2/artist/"+artist && attempts.Add(1) == 1 {
			return nil, context.DeadlineExceeded
		}
		return base.RoundTrip(req)
	})
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, &httpClient, nil), cache)
	operations := service.NewOperations(repo)
	providerWorker := NewProviderFetchWorker(fetch, operations)
	client, pool, err := PrepareWithWorkersAndCapacity(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, providerWorker)
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
	}, WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 2, MusicBrainzUsesSelfHosted: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fetch.WithDurableOperations(repo, client)
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	defer unsubscribe()
	failures, unsubscribeFailures := client.Subscribe(river.EventKindJobFailed, river.EventKindJobCancelled)
	defer unsubscribeFailures()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer unblockOnce()
	op, err := fetch.StartProviderOperation(ctx, "artist_release_browse", artist, 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("artist lookup did not retry automatically after transport timeout")
	}
	var cardJobID int64
	if err := db.NewRaw(`SELECT next.id FROM river_job prev JOIN river_job next
		ON next.id=(prev.metadata->>'mb_successor')::bigint
		WHERE prev.kind=? AND prev.state='completed' AND prev.attempt=1
		AND next.state='running' AND next.attempt=1 AND next.args=prev.args AND next.id<>prev.id`,
		(persistence.MusicBrainzArtistCardArgs{}).Kind()).Scan(ctx, &cardJobID); err != nil {
		t.Fatalf("transport failure did not create an independent successor: %v", err)
	}
	awaitRiverCompletion(t, ctx, events, *op.RiverJobID)
	completed := readScanDispatchOperation(t, ctx, repo, op.ID)
	if completed.State != "succeeded" || completed.Stage != "provider_response_saved" || browseCalls.Load() != 1 {
		t.Fatalf("browse state=%s/%s requests=%d", completed.State, completed.Stage, browseCalls.Load())
	}
	page, err := fetch.CachedResponse(ctx, "artist-release-browse:"+artist+":0:100")
	if err != nil || page != nil {
		t.Fatalf("shared browse page = %+v, %v; want miss", page, err)
	}
	reused, err := fetch.StartProviderOperation(ctx, "artist_release_browse", artist, 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	awaitRiverCompletion(t, ctx, events, *reused.RiverJobID)
	second := readScanDispatchOperation(t, ctx, repo, reused.ID)
	if second.State != "succeeded" || second.Stage != "provider_response_saved" {
		t.Fatalf("second browse state=%s/%s", second.State, second.Stage)
	}
	var cardJobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, (persistence.MusicBrainzArtistCardArgs{}).Kind()).Scan(ctx, &cardJobs); err != nil {
		t.Fatal(err)
	}
	if cardJobs != 2 || browseCalls.Load() != 2 {
		t.Fatalf("active artist jobs=%d browse requests=%d", cardJobs, browseCalls.Load())
	}
	unblockOnce()
	select {
	case event := <-failures:
		if event == nil || event.Kind != river.EventKindJobCancelled || event.Job == nil ||
			event.Job.ID != cardJobID || event.Job.State != rivertype.JobStateCancelled || event.Job.Attempt != 1 {
			t.Fatalf("expected artist job cancellation after HTTP 503: %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("artist job was not cancelled after HTTP 503")
	}
	if attempts.Load() != 2 || cardCalls.Load() != 1 {
		t.Fatalf("before explicit retry: attempts=%d requests=%d", attempts.Load(), cardCalls.Load())
	}
	healthy.Store(true)
	if _, err := client.JobRetry(ctx, cardJobID); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-failures:
		if event == nil || event.Kind != river.EventKindJobCancelled || event.Job == nil || event.Job.ID != cardJobID ||
			attempts.Load() != 2 || cardCalls.Load() != 1 {
			t.Fatalf("terminal job replay repeated HTTP: %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("terminal artist delivery was not replayed")
	}
	independent, err := client.Insert(ctx, persistence.MusicBrainzArtistCardArgs{
		SourceID: *op.ProviderSourceID, ConfigurationIdentity: *op.ProviderConfigurationIdentity, ArtistMBID: artist,
	}, nil)
	if err != nil || independent.UniqueSkippedAsDuplicate || independent.Job.ID == cardJobID {
		t.Fatalf("independent demand blocked by terminal response: %v", err)
	}
	awaitRiverCompletion(t, ctx, events, independent.Job.ID)
	card, err := fetch.CachedResponse(ctx, "artist-lookup:"+artist)
	if err != nil || card == nil || card.FetchedAt == nil || len(card.Payload) == 0 || browseCalls.Load() != 2 {
		t.Fatalf("artist card=%+v browse requests=%d err=%v", card, browseCalls.Load(), err)
	}
	calls := cardCalls.Load()
	if attempts.Load() != 3 || calls != 2 {
		t.Fatalf("after explicit retry: attempts=%d requests=%d", attempts.Load(), calls)
	}
	if err := fetch.ExecuteArtistCard(ctx, persistence.MusicBrainzArtistCardArgs{
		SourceID: card.ProviderSourceID, ConfigurationIdentity: "stale", ArtistMBID: artist,
	}); err != nil || cardCalls.Load() != calls {
		t.Fatalf("stale artist job made HTTP requests: calls=%d err=%v", cardCalls.Load(), err)
	}
	again, err := fetch.StartProviderOperation(ctx, "artist_release_browse", artist, 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	awaitRiverCompletion(t, ctx, events, *again.RiverJobID)
	third := readScanDispatchOperation(t, ctx, repo, again.ID)
	if third.State != "succeeded" || third.Stage != "provider_response_saved" {
		t.Fatalf("third browse state=%s/%s", third.State, third.Stage)
	}
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, (persistence.MusicBrainzArtistCardArgs{}).Kind()).Scan(ctx, &cardJobs); err != nil {
		t.Fatal(err)
	}
	if cardJobs != 4 || browseCalls.Load() != 3 {
		t.Fatalf("completed artist job blocked new enqueue: jobs=%d browse=%d", cardJobs, browseCalls.Load())
	}
}

// Both worker scenarios expect exactly the artist lookup and its first
// browse page. A new job attempt makes a separate request.
func isArtistCardRequest(t *testing.T, r *http.Request, artist string) bool {
	t.Helper()
	query := r.URL.Query()
	card := r.URL.Path == "/ws/2/artist/"+artist
	browse := r.URL.Path == "/ws/2/release/" && query.Get("artist") == artist &&
		query.Get("offset") == "0" && query.Get("limit") == "100"
	if r.Method != http.MethodGet || query.Has("query") || (!card && !browse) {
		t.Errorf("unexpected provider request: %s %s", r.Method, r.URL)
	}
	return card
}
