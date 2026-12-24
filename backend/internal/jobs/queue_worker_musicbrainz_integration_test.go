//go:build integration

package jobs

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzRestoredLimitAndLiveTransitions(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store := persistence.NewSettingsRepository(db)
	writer := settings.New(store, nil)
	initial, err := writer.ReadBackgroundLoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("build default self-hosted concurrency=%d", initial.MusicBrainzSelfHostedConcurrency)
	saved := initial
	saved.MusicBrainzSelfHostedConcurrency = 4
	if err := writer.UpdateBackgroundLoadSettings(ctx, saved, initial); err != nil {
		t.Fatal(err)
	}
	registry := settings.New(store, nil)
	load, err := registry.ReadBackgroundLoadSettings(ctx)
	if err != nil || load.MusicBrainzSelfHostedConcurrency != 4 {
		t.Fatalf("restored load=%+v err=%v, want 4", load, err)
	}
	limits := NewQueueWorkerLimits(WorkerCapacity{
		SourceAnalysis: 1, MusicBrainzSelfHosted: load.MusicBrainzSelfHostedConcurrency,
		MusicBrainzUsesSelfHosted: true, QueueWorkers: load.QueueWorkers,
	})
	registry.SetBackgroundLoadObserver(func(next settings.BackgroundLoadSettings) {
		limits.ApplyBackgroundLoad(next.QueueWorkers, next.MusicBrainzSelfHostedConcurrency)
	})
	started := make(chan pipelineDelivery, 16)
	release := make(chan struct{})
	client, listener, err := PrepareWithWorkerLimits(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &pipelineQueueProbe[service.ProviderFetchOperationArgs]{started: started, release: release})
	}, limits)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// This deliberately unconfirmed row models old database state, not a held worker.
	stale, err := client.Insert(ctx, service.ProviderFetchOperationArgs{OperationID: uuid.New()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running', attempt=1, attempted_at=now() WHERE id=?`, stale.Job.ID); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if _, err := client.Insert(ctx, service.ProviderFetchOperationArgs{OperationID: uuid.New()}, nil); err != nil {
			t.Fatal(err)
		}
	}
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer close(release)
	defer StartQueueWorkerWakeups(ctx, client, limits, slog.Default(), nil)()
	waitStarts := func(n int) {
		t.Helper()
		for range n {
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	noStart := func() {
		t.Helper()
		select {
		case job := <-started:
			t.Fatalf("unexpected start: %d", job.id)
		case <-time.After(2 * river.FetchPollIntervalDefault):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	complete := func() {
		t.Helper()
		select {
		case release <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case <-events:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	check := func(label string, held, ready int) {
		t.Helper()
		queueSnapshot, err := persistence.NewSetupManagerRepository(db).ReadPipelineQueueSnapshot(ctx, []string{persistence.MusicBrainzFetchQueue})
		if err != nil {
			t.Fatal(err)
		}
		states := queueSnapshot.Queues
		var fetched int
		err = db.NewRaw(`SELECT count(*) FROM river_job WHERE queue = ? AND state = 'running' AND id <> ?`, persistence.MusicBrainzFetchQueue, stale.Job.ID).Scan(ctx, &fetched)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: fetched_running=%d held=%d snapshot_busy=%d ready=%d stale=1", label, fetched, held, states[0].Busy, states[0].Ready)
		if fetched != held || states[0].Busy != held+1 || states[0].Ready != ready {
			t.Fatalf("%s: unexpected counts", label)
		}
	}
	waitStarts(4)
	noStart()
	check("startup", 4, 6)
	next := load
	next.MusicBrainzSelfHostedConcurrency = 2
	if err := registry.UpdateBackgroundLoadSettings(ctx, next, load); err != nil {
		t.Fatal(err)
	}
	noStart()
	check("lowered", 4, 6)
	complete()
	complete()
	noStart()
	check("at lowered limit", 2, 6)
	complete()
	waitStarts(1)
	check("refilled", 2, 5)
	up := next
	up.MusicBrainzSelfHostedConcurrency = 4
	if err := registry.UpdateBackgroundLoadSettings(ctx, up, next); err != nil {
		t.Fatal(err)
	}
	waitStarts(2)
	check("raised", 4, 3)
	limits.SetMusicBrainzSelfHosted(false)
	noStart()
	complete()
	complete()
	complete()
	noStart()
	check("public at limit", 1, 3)
	complete()
	waitStarts(1)
	check("public refill", 1, 2)
}
