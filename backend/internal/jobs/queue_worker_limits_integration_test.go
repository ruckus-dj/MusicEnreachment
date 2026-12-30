//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// Wake the real producer and wait for its next capacity decision while workers
// are blocked. Only the producer can set the backlog flag again.
func waitForBlockedFetch(t *testing.T, ctx context.Context, client *river.Client[*sql.Tx], limits *QueueWorkerLimits, queue string, starts <-chan pipelineDelivery) {
	t.Helper()
	flag := limits.backlogged[queue]
	flag.Store(false)
	if err := client.Driver().GetExecutor().NotifyMany(ctx, &riverdriver.NotifyManyParams{
		Schema: client.Schema(), Topic: "river_insert", Payload: []string{`{"queue":"` + queue + `"}`},
	}); err != nil {
		t.Fatal(err)
	}
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !flag.Load() {
		select {
		case job := <-starts:
			t.Fatalf("%s claimed job %d at capacity", queue, job.id)
		case <-ctx.Done():
			t.Fatalf("waiting for %s fetch: %v", queue, ctx.Err())
		case <-tick.C:
		}
	}
}

func waitForQueueStarts(t *testing.T, ctx context.Context, starts <-chan pipelineDelivery, queue string, count int) {
	t.Helper()
	for range count {
		select {
		case delivery := <-starts:
			if delivery.queue != queue {
				t.Fatalf("started in %q, want %q", delivery.queue, queue)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for %s workers: %v", queue, ctx.Err())
		}
	}
}

func completeQueueJob(t *testing.T, ctx context.Context, release chan<- struct{}, events <-chan *river.Event, queue string) {
	t.Helper()
	select {
	case release <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case event := <-events:
		if event.Job.Queue != queue {
			t.Fatalf("completed %q, want %q", event.Job.Queue, queue)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestRiverWorkerLimitsResizeWithoutClaimingBacklog(t *testing.T) {
	// This test measures process-wide goroutine growth while workers are
	// blocked, so it must not run in parallel with other fixtures.
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	analysisStarted, matchingStarted := make(chan pipelineDelivery, 128), make(chan pipelineDelivery, 128)
	releaseAnalysis, releaseMatching := make(chan struct{}), make(chan struct{})
	store := persistence.NewSettingsRepository(db)
	if err := settings.New(store, nil).SetSourceFileConcurrency(ctx, 3); err != nil {
		t.Fatal(err)
	}
	registry := settings.New(store, nil)
	analysisLimit, err := registry.GetSourceFileConcurrency(ctx)
	if err != nil {
		t.Fatal(err)
	}
	load, err := registry.ReadBackgroundLoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	initial := settings.DefaultBackgroundLoadSettings()
	initial.QueueWorkers[persistence.MatchingLocalQueue] = 1
	if err := registry.UpdateBackgroundLoadSettings(ctx, initial, load); err != nil {
		t.Fatal(err)
	}
	load = initial
	limits := NewQueueWorkerLimits(WorkerCapacity{
		SourceAnalysis: analysisLimit, MusicBrainzSelfHosted: load.MusicBrainzSelfHostedConcurrency, QueueWorkers: load.QueueWorkers,
	})
	registry.WithConcurrencyObserver(limits.SetSourceAnalysis)
	registry.SetBackgroundLoadObserver(func(next settings.BackgroundLoadSettings) {
		limits.ApplyBackgroundLoad(next.QueueWorkers, next.MusicBrainzSelfHostedConcurrency)
	})
	client, listener, err := PrepareWithWorkerLimits(
		ctx, testpostgres.URL(t, db), db.DB,
		func(workers *river.Workers) {
			river.AddWorker(workers, &pipelineQueueProbe[service.SourceAnalysisJobArgs]{
				started: analysisStarted, release: releaseAnalysis,
			})
			river.AddWorker(workers, &pipelineQueueProbe[persistence.IncomingMatchingReconcileJobArgs]{
				started: matchingStarted, release: releaseMatching,
			})
		},
		limits,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	insertAnalysis := func(count int) {
		t.Helper()
		batch := make([]river.InsertManyParams, count)
		for i := range batch {
			batch[i] = river.InsertManyParams{
				Args:       service.SourceAnalysisJobArgs{OperationID: uuid.New()},
				InsertOpts: &river.InsertOpts{Queue: service.SourceAnalysisQueue},
			}
		}
		if _, err := client.InsertMany(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	insertAnalysis(3)
	for range 2 {
		if _, err := client.Insert(ctx, persistence.IncomingMatchingReconcileJobArgs{EventID: uuid.New()}, nil); err != nil {
			t.Fatal(err)
		}
	}

	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer close(releaseAnalysis)
	defer close(releaseMatching)
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	defer unsubscribe()

	assertQueue := func(queue string, wantRunning, wantReady int) {
		t.Helper()

		var count struct {
			Running int
			Ready   int
		}
		err := db.NewRaw(`SELECT count(*) FILTER (WHERE state = 'running' AND attempt = 1) AS running,
			count(*) FILTER (WHERE state = 'available' AND attempt = 0) AS ready
			FROM river_job WHERE queue = ?`, queue).Scan(ctx, &count)
		if err != nil || count.Running != wantRunning || count.Ready != wantReady {
			t.Fatalf("River counts = %+v (%v), want running=%d ready=%d", count, err, wantRunning, wantReady)
		}
	}

	waitForQueueStarts(t, ctx, analysisStarted, service.SourceAnalysisQueue, 3)
	waitForQueueStarts(t, ctx, matchingStarted, persistence.MatchingLocalQueue, 1)
	assertQueue(persistence.MatchingLocalQueue, 1, 1)
	baseline := runtime.NumGoroutine()
	const (
		backlog = 1201
		// This is a process-wide sample: allow for background goroutines
		// starting after the baseline (42 observed in Windows CI). The
		// bound still rules out allocating a goroutine per ready delivery.
		maxBackgroundGrowth = 64
	)
	insertAnalysis(backlog)
	waitForBlockedFetch(t, ctx, client, limits, service.SourceAnalysisQueue, analysisStarted)
	assertQueue(service.SourceAnalysisQueue, 3, backlog)
	if growth := runtime.NumGoroutine() - baseline; growth > maxBackgroundGrowth {
		t.Fatalf("with %d ready deliveries, goroutine count grew by %d (limit %d)", backlog, growth, maxBackgroundGrowth)
	}

	if err := registry.SetSourceFileConcurrency(ctx, 2); err != nil {
		t.Fatal(err)
	}
	assertQueue(service.SourceAnalysisQueue, 3, backlog) // Existing work is left alone.
	completeQueueJob(t, ctx, releaseAnalysis, events, service.SourceAnalysisQueue)
	waitForBlockedFetch(t, ctx, client, limits, service.SourceAnalysisQueue, analysisStarted)
	assertQueue(service.SourceAnalysisQueue, 2, backlog) // Exactly at the new limit: do not claim.
	completeQueueJob(t, ctx, releaseAnalysis, events, service.SourceAnalysisQueue)
	waitForQueueStarts(t, ctx, analysisStarted, service.SourceAnalysisQueue, 1)
	assertQueue(service.SourceAnalysisQueue, 2, backlog-1)

	// No inserts or completions wake either pool on these increases.
	if err := registry.SetSourceFileConcurrency(ctx, 4); err != nil {
		t.Fatal(err)
	}
	waitForQueueStarts(t, ctx, analysisStarted, service.SourceAnalysisQueue, 2)
	assertQueue(service.SourceAnalysisQueue, 4, backlog-3)
	assertQueue(persistence.MatchingLocalQueue, 1, 1)
	next := settings.DefaultBackgroundLoadSettings()
	next.QueueWorkers[persistence.MatchingLocalQueue] = 2
	if err := registry.UpdateBackgroundLoadSettings(ctx, next, load); err != nil {
		t.Fatal(err)
	}
	waitForQueueStarts(t, ctx, matchingStarted, persistence.MatchingLocalQueue, 1)
	assertQueue(service.SourceAnalysisQueue, 4, backlog-3)
}

func TestRiverWorkerLimitsRefillBeforePolling(t *testing.T) {
	t.Parallel()

	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config, err := newListenerConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	limits := NewQueueWorkerLimits(WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 1})
	started := make(chan pipelineDelivery, 3)
	release := make(chan struct{})
	workers := river.NewWorkers()
	river.AddWorker(workers, &pipelineQueueProbe[service.SourceAnalysisJobArgs]{started: started, release: release})
	driver := &queueCapacityDriver{Driver: riverdatabasesql.NewWithPgxListener(db.DB, listener), limits: limits}
	client, err := river.NewClient[*sql.Tx](driver, &river.Config{
		Workers: workers, FetchPollInterval: time.Minute,
		Queues: map[string]river.QueueConfig{service.SourceAnalysisQueue: {MaxWorkers: settings.MaxBackgroundWorkers}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := client.Insert(ctx, service.SourceAnalysisJobArgs{OperationID: uuid.New()},
			&river.InsertOpts{Queue: service.SourceAnalysisQueue}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer close(release)
	defer StartQueueWorkerWakeups(ctx, client, limits, slog.Default(), nil)()
	for i := range 3 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatalf("delivery %d didn't start before polling: %v", i+1, ctx.Err())
		}
		select {
		case release <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestMusicBrainzQueueReservesSlotForRequiredLookup(t *testing.T) {
	t.Parallel()

	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	requiredStarted := make(chan pipelineDelivery, 1)
	matchingStarted := make(chan pipelineDelivery, 1)
	matchingRelease := make(chan struct{})
	catalogStarted := make(chan pipelineDelivery, 4)
	release := make(chan struct{})
	limits := NewQueueWorkerLimits(WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 3, MusicBrainzUsesSelfHosted: true})
	client, listener, err := PrepareWithWorkerLimits(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &pipelineQueueProbe[service.ProviderFetchOperationArgs]{started: requiredStarted, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[service.MatchingEvaluationOperationArgs]{started: matchingStarted, release: matchingRelease})
		river.AddWorker(workers, &pipelineQueueProbe[persistence.PublishedSearchArgs]{started: catalogStarted, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[persistence.MusicBrainzCatalogEntityArgs]{started: catalogStarted, release: release})
	}, limits)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sourceID := uuid.New()
	published := persistence.PublishedSearchArgs{Code: "musicbrainz", ReleaseID: uuid.New(), DeliveryID: uuid.New(),
		SourceID: sourceID, ConfigurationIdentity: "test"}
	background, err := client.Insert(ctx, published, nil)
	if err != nil || background.Job.Queue != persistence.MusicBrainzFetchQueue || background.Job.Priority != 4 {
		t.Fatalf("published search routing: %+v %v", background, err)
	}
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer close(release)

	defer close(matchingRelease)
	waitForQueueStarts(t, ctx, catalogStarted, persistence.MusicBrainzFetchQueue, 1)
	for range 3 {
		if _, err := client.Insert(ctx, persistence.MusicBrainzCatalogEntityArgs{
			SourceID: sourceID, ConfigurationIdentity: "test", EntityKind: "recording", MBID: uuid.NewString(),
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.Insert(ctx, service.MusicBrainzTTLBackgroundArgs{OperationID: uuid.New()}, nil); err != nil {
		t.Fatal(err)
	}
	waitForQueueStarts(t, ctx, catalogStarted, persistence.MusicBrainzFetchQueue, 1)
	// Recording hydration uses the matching wake kind on the provider queue.
	wake, err := client.Insert(ctx, persistence.MatchingEvaluationWakeArgs{OperationID: uuid.New()}, persistence.MusicBrainzFetchOpts("", nil))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case delivery := <-matchingStarted:
		if delivery.id != wake.Job.ID || delivery.queue != persistence.MusicBrainzFetchQueue {
			t.Fatalf("wrong protected matching wake: %+v", delivery)
		}
	case <-catalogStarted:
		t.Fatal("background work occupied the protected matching slot")
	case <-ctx.Done():
		t.Fatal("matching wake blocked behind the catalog")
	}
	completeQueueJob(t, ctx, matchingRelease, events, persistence.MusicBrainzFetchQueue)
	required, err := client.Insert(ctx, service.ProviderFetchOperationArgs{OperationID: uuid.New()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case delivery := <-requiredStarted:
		if delivery.id != required.Job.ID {
			t.Fatalf("background TTL delivery %d occupied the protected slot", delivery.id)
		}
	case <-catalogStarted:
		t.Fatal("catalog occupied the protected slot")
	case <-ctx.Done():
		t.Fatal("required lookup could not start while the catalog was blocked")
	}

	// Priority chooses the next eligible job, without granting the reserved slot.
	// Release two of three workers, then drain both survivors in single-slot mode.
	for _, single := range []bool{false, true} {
		limits.SetMusicBrainzSelfHosted(!single)
		args := persistence.MusicBrainzCatalogEntityArgs{
			SourceID: sourceID, ConfigurationIdentity: "test", EntityKind: "recording",
			MBID: uuid.NewString(), RecordingIDs: []string{uuid.NewString(), uuid.NewString()}, Manual: true,
		}
		opts := args.InsertOpts()
		opts.Priority = 1
		manual, err := client.Insert(ctx, args, &opts)
		if err != nil {
			t.Fatal(err)
		}
		completeQueueJob(t, ctx, release, events, persistence.MusicBrainzFetchQueue)
		waitForBlockedFetch(t, ctx, client, limits, persistence.MusicBrainzFetchQueue, catalogStarted)
		completeQueueJob(t, ctx, release, events, persistence.MusicBrainzFetchQueue)
		select {
		case started := <-catalogStarted:
			if started.id != manual.Job.ID {
				t.Fatalf("single=%t: got job %d before manual browse %d", single, started.id, manual.Job.ID)
			}
		case <-ctx.Done():
			t.Fatalf("single=%t: manual browse blocked after capacity returned", single)
		}
	}
	completeQueueJob(t, ctx, release, events, persistence.MusicBrainzFetchQueue)
}
