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
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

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

	waitForStarts := func(starts <-chan pipelineDelivery, queue string, count int) {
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
	noAnalysisStart := func() {
		t.Helper()
		timer := time.NewTimer(2 * river.FetchPollIntervalDefault)
		defer timer.Stop()
		select {
		case delivery := <-analysisStarted:
			t.Fatalf("analysis job %d claimed while at capacity", delivery.id)
		case <-timer.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	completeAnalysis := func() {
		t.Helper()
		select {
		case releaseAnalysis <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case event := <-events:
			if event.Job.Queue != service.SourceAnalysisQueue {
				t.Fatalf("completed %q, want analysis", event.Job.Queue)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	assertAnalysis := func(wantRunning, wantReady int) {
		t.Helper()
		var count struct {
			Running int
			Ready   int
		}
		err := db.NewRaw(`SELECT count(*) FILTER (WHERE state = 'running' AND attempt = 1) AS running,
			count(*) FILTER (WHERE state = 'available' AND attempt = 0) AS ready
			FROM river_job WHERE queue = ?`, service.SourceAnalysisQueue).Scan(ctx, &count)
		if err != nil || count.Running != wantRunning || count.Ready != wantReady {
			t.Fatalf("River counts = %+v (%v), want running=%d ready=%d", count, err, wantRunning, wantReady)
		}
	}

	waitForStarts(analysisStarted, service.SourceAnalysisQueue, 3)
	waitForStarts(matchingStarted, persistence.MatchingLocalQueue, 1)
	baseline := runtime.NumGoroutine()
	const (
		backlog = 1201
		// This is a process-wide sample: allow for background goroutines
		// starting after the baseline (42 observed in Windows CI). The
		// bound still rules out allocating a goroutine per ready delivery.
		maxBackgroundGrowth = 64
	)
	insertAnalysis(backlog)
	noAnalysisStart()
	assertAnalysis(3, backlog)
	if growth := runtime.NumGoroutine() - baseline; growth > maxBackgroundGrowth {
		t.Fatalf("with %d ready deliveries, goroutine count grew by %d (limit %d)", backlog, growth, maxBackgroundGrowth)
	}

	if err := registry.SetSourceFileConcurrency(ctx, 2); err != nil {
		t.Fatal(err)
	}
	assertAnalysis(3, backlog) // Existing work is left alone.
	completeAnalysis()
	noAnalysisStart()
	assertAnalysis(2, backlog) // Exactly at the new limit: do not claim.
	completeAnalysis()
	waitForStarts(analysisStarted, service.SourceAnalysisQueue, 1)
	assertAnalysis(2, backlog-1)

	// No inserts or completions wake either pool on these increases.
	if err := registry.SetSourceFileConcurrency(ctx, 4); err != nil {
		t.Fatal(err)
	}
	waitForStarts(analysisStarted, service.SourceAnalysisQueue, 2)
	assertAnalysis(4, backlog-3)
	next := settings.DefaultBackgroundLoadSettings()
	next.QueueWorkers[persistence.MatchingLocalQueue] = 2
	if err := registry.UpdateBackgroundLoadSettings(ctx, next, load); err != nil {
		t.Fatal(err)
	}
	waitForStarts(matchingStarted, persistence.MatchingLocalQueue, 1)
	assertAnalysis(4, backlog-3)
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
	catalogStarted := make(chan pipelineDelivery, 4)
	release := make(chan struct{})
	client, listener, err := PrepareWithWorkersAndCapacity(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &pipelineQueueProbe[service.ProviderFetchOperationArgs]{started: requiredStarted, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[persistence.MusicBrainzCatalogEntityArgs]{started: catalogStarted, release: release})
	}, WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 3, MusicBrainzUsesSelfHosted: true})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sourceID := uuid.New()
	for range 4 {
		if _, err := client.Insert(ctx, persistence.MusicBrainzCatalogEntityArgs{
			SourceID: sourceID, ConfigurationIdentity: "test", EntityKind: "recording", MBID: uuid.NewString(),
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.Insert(ctx, service.MusicBrainzTTLBackgroundArgs{OperationID: uuid.New()}, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer close(release)

	for range 2 {
		select {
		case <-catalogStarted:
		case <-ctx.Done():
			t.Fatal("catalog did not fill its available slots")
		}
	}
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
}
