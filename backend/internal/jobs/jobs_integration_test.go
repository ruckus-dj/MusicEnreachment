//go:build integration

package jobs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
)

func TestRiverPipelineQueuesAreIndependent(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	started := make(chan pipelineDelivery, 16)
	release := make(chan struct{})
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &pipelineQueueProbe[service.ScanSourceJobArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[SourceAnalysisPendingDispatchArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[service.SourceAnalysisJobArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[persistence.IncomingMatchingReconcileJobArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[persistence.PublicationAutoAlbumArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[publication.TrackArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[service.OperationJobArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[service.ProviderFetchOperationArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[CleanupArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[ArtistMatchingReviewRefreshArgs]{started: started, release: release})
		river.AddWorker(workers, &pipelineQueueProbe[MatchingLocalRecheckArgs]{started: started, release: release})
	}, NewCleanupPeriodicJob(), NewArtistMatchingReviewRefreshPeriodicJob(), NewMatchingLocalRecheckPeriodicJob())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	cases := []struct {
		args    river.JobArgs
		options *river.InsertOpts
		queue   string
	}{
		{args: service.ScanSourceJobArgs{OperationID: uuid.New()}, queue: service.SourceScanQueue},
		{args: SourceAnalysisPendingDispatchArgs{}, queue: PipelineDispatchQueue},
		{
			args:    service.SourceAnalysisJobArgs{OperationID: uuid.New()},
			options: &river.InsertOpts{Queue: service.SourceAnalysisQueue},
			queue:   service.SourceAnalysisQueue,
		},
		{args: persistence.IncomingMatchingReconcileJobArgs{EventID: uuid.New()}, queue: persistence.MatchingLocalQueue},
		{
			args:    persistence.PublicationAutoAlbumArgs{ApplyOperationID: uuid.New(), Delivery: uuid.New()},
			options: &river.InsertOpts{Queue: persistence.PublicationAutoAlbumQueue},
			queue:   persistence.PublicationAutoAlbumQueue,
		},
		{args: publication.TrackArgs{OperationID: uuid.New()}, queue: publication.Queue},
		{
			args:    publication.TrackArgs{OperationID: uuid.New()},
			options: &river.InsertOpts{Queue: publication.PreparationQueue},
			queue:   publication.PreparationQueue,
		},
		{args: service.OperationJobArgs{OperationID: uuid.New()}, queue: service.ToolsOperationQueue},
		{args: service.ProviderFetchOperationArgs{OperationID: uuid.New()}, queue: service.ProviderFetchQueue},
		{
			args:    service.ProviderFetchOperationArgs{OperationID: uuid.New()},
			options: &river.InsertOpts{Queue: service.MusicBrainzSelfHostedFetchQueue},
			queue:   service.MusicBrainzSelfHostedFetchQueue,
		},
		{
			args:    service.ProviderFetchOperationArgs{OperationID: uuid.New()},
			options: &river.InsertOpts{Queue: service.AcoustIDFetchQueue},
			queue:   service.AcoustIDFetchQueue,
		},
	}
	queued := make(map[int64]string, len(cases))
	for _, tt := range cases {
		inserted, err := client.Insert(ctx, tt.args, tt.options)
		if err != nil {
			t.Fatalf("insert %s: %v", tt.args.Kind(), err)
		}
		if inserted.Job.Queue != tt.queue {
			t.Fatalf("insert %s: queue %q, want %q", tt.args.Kind(), inserted.Job.Queue, tt.queue)
		}
		queued[inserted.Job.ID] = tt.queue
	}
	backlog, err := client.Insert(ctx, service.ProviderFetchOperationArgs{OperationID: uuid.New()}, &river.InsertOpts{
		Queue: service.ProviderFetchQueue, Priority: 4,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer close(release)
	periodic := map[string]string{
		(CleanupArgs{}).Kind():                     persistence.MaintenanceQueue,
		(ArtistMatchingReviewRefreshArgs{}).Kind(): MatchingReviewQueue,
		(MatchingLocalRecheckArgs{}).Kind():        MatchingLocalRecheckQueue,
	}
	// All lanes must start before any lane can finish.
	for len(queued)+len(periodic) > 0 {
		select {
		case job := <-started:
			if queue, ok := periodic[job.kind]; ok {
				if job.queue != queue {
					t.Fatalf("periodic %s started in queue %q, want %q", job.kind, job.queue, queue)
				}
				delete(periodic, job.kind)
				continue
			}
			if queue, ok := queued[job.id]; !ok || job.queue != queue {
				t.Fatalf("unexpected start: ID %d, queue %q; waiting for %v", job.id, job.queue, queued)
			}
			delete(queued, job.id)
		case <-ctx.Done():
			t.Fatalf("waiting for jobs %v, periodic jobs %v: %v", queued, periodic, ctx.Err())
		}
	}
	waiting, err := client.JobGet(ctx, backlog.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.State != rivertype.JobStateAvailable || waiting.Attempt != 0 {
		t.Fatalf("provider backlog changed while its worker was occupied: state=%s attempt=%d", waiting.State, waiting.Attempt)
	}
}

func TestRiverRejectsUnconfiguredQueuesWithoutPartialBatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[service.ScanSourceJobArgs]) error {
			return nil
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	cases := []struct {
		queue   string
		options *river.InsertOpts
	}{
		{queue: river.QueueDefault},
		{queue: "unconfigured", options: &river.InsertOpts{Queue: "unconfigured"}},
	}
	for _, tt := range cases {
		t.Run(tt.queue, func(t *testing.T) {
			_, err := client.InsertMany(ctx, []river.InsertManyParams{
				{Args: service.ScanSourceJobArgs{OperationID: uuid.New()}},
				{Args: BootstrapArgs{}, InsertOpts: tt.options},
			})
			if err == nil || !strings.Contains(err.Error(), `no River worker pool for job "bootstrap" in queue "`+tt.queue+`"`) {
				t.Fatalf("batch insert error = %v; want unconfigured queue %q", err, tt.queue)
			}
			var count int
			if err := db.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &count); err != nil || count != 0 {
				t.Fatalf("River jobs after refused insertion = %d, %v; want none", count, err)
			}
		})
	}
}

type pipelineDelivery struct {
	id    int64
	queue string
	kind  string
}

type pipelineQueueProbe[T river.JobArgs] struct {
	river.WorkerDefaults[T]
	started chan<- pipelineDelivery
	release <-chan struct{}
}

func (worker *pipelineQueueProbe[T]) Work(ctx context.Context, job *river.Job[T]) error {
	worker.started <- pipelineDelivery{id: job.ID, queue: job.Queue, kind: job.Kind}
	select {
	case <-worker.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestAutomaticAlbumRetryYieldsToReadyWork(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	first, second := uuid.New(), uuid.New()
	albums := &serialAlbumFixture{first: first, attempts: make(chan uuid.UUID, 3)}
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewPublicationAutoAlbumWorker(albums, albums))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, id := range []uuid.UUID{first, second} {
		if _, err := client.Insert(ctx, persistence.PublicationAutoAlbumArgs{ApplyOperationID: id, Delivery: uuid.New()},
			&river.InsertOpts{Queue: persistence.PublicationAutoAlbumQueue, MaxAttempts: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	for _, want := range []uuid.UUID{first, second, first} {
		select {
		case got := <-albums.attempts:
			if got != want {
				t.Fatalf("admission attempt = %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("album %s never reached admission: %v", want, ctx.Err())
		}
	}
}

type serialAlbumFixture struct {
	first    uuid.UUID
	failed   bool
	attempts chan uuid.UUID
}

func (*serialAlbumFixture) ReadPublicationAutoAlbumDelivery(_ context.Context, id, delivery uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error) {
	return &persistence.PublicationAutoAlbumRequest{ApplyOperationID: id, Delivery: delivery}, nil
}

func (*serialAlbumFixture) CompletePublicationAutoAlbumDelivery(context.Context, uuid.UUID, uuid.UUID, bool) error {
	return nil
}

func (fixture *serialAlbumFixture) AdmitAutomaticAlbum(_ context.Context, request persistence.PublicationAutoAlbumRequest) error {
	fixture.attempts <- request.ApplyOperationID
	if request.ApplyOperationID == fixture.first && !fixture.failed {
		fixture.failed = true
		return errors.New("temporary test error")
	}
	return nil
}
