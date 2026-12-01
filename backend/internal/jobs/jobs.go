package jobs

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// BootstrapArgs keeps River startable before application jobs are introduced.
// No bootstrap jobs are scheduled automatically.
type BootstrapArgs struct{}

func (BootstrapArgs) Kind() string { return "bootstrap" }

type bootstrapWorker struct {
	river.WorkerDefaults[BootstrapArgs]
}

func (*bootstrapWorker) Work(context.Context, *river.Job[BootstrapArgs]) error { return nil }

func StartWithWorkers(ctx context.Context, databaseURL string, database *sql.DB, register func(*river.Workers), periodicJobs ...*river.PeriodicJob) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	client, listenerPool, err := PrepareWithWorkers(ctx, databaseURL, database, register, periodicJobs...)
	if err != nil {
		return nil, nil, err
	}
	if err := client.Start(ctx); err != nil {
		listenerPool.Close()
		return nil, nil, fmt.Errorf("start River: %w", err)
	}
	return client, listenerPool, nil
}

// PrepareWithWorkers constructs an unstarted client so recovery can enqueue
// durable work before any worker begins consuming it.
func PrepareWithWorkers(ctx context.Context, databaseURL string, database *sql.DB, register func(*river.Workers), periodicJobs ...*river.PeriodicJob) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	return PrepareWithWorkersAndCapacity(ctx, databaseURL, database, register, WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 1}, periodicJobs...)
}

// WorkerCapacity configures the consumer counts read from settings at startup.
// Request and file limits are additionally enforced where the work is done.
type WorkerCapacity struct {
	SourceAnalysis        int
	MusicBrainzSelfHosted int
}

func PrepareWithWorkersAndCapacity(ctx context.Context, databaseURL string, database *sql.DB, register func(*river.Workers), capacity WorkerCapacity, periodicJobs ...*river.PeriodicJob) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	if capacity.SourceAnalysis < 1 {
		return nil, nil, fmt.Errorf("source file concurrency must be positive")
	}
	if capacity.MusicBrainzSelfHosted < 1 {
		return nil, nil, fmt.Errorf("self-hosted MusicBrainz concurrency must be positive")
	}
	return prepareWithWorkers(ctx, databaseURL, database, register, capacity, periodicJobs...)
}

// StartAnalysisConsumer starts an additional River client consuming only the
// source-analysis queue. Each client has an independent River worker limit;
// callers share the same durable worker registration and admission authority.
func StartAnalysisConsumer(ctx context.Context, databaseURL string, database *sql.DB, register func(*river.Workers), maxWorkers int) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	return StartAnalysisConsumerWithLifetime(ctx, ctx, databaseURL, database, register, maxWorkers)
}

// StartAnalysisConsumerWithLifetime bounds setup by startCtx while keeping a
// successfully started client's lifetime attached to lifetimeCtx.
func StartAnalysisConsumerWithLifetime(startCtx, lifetimeCtx context.Context, databaseURL string, database *sql.DB, register func(*river.Workers), maxWorkers int) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	if maxWorkers < 1 || maxWorkers > 10000 {
		return nil, nil, fmt.Errorf("source analysis consumer capacity must be between 1 and 10000")
	}
	if database == nil {
		return nil, nil, fmt.Errorf("start River analysis consumer: database pool is required")
	}
	listenerConfig, err := newListenerConfig(databaseURL)
	if err != nil {
		return nil, nil, err
	}
	listenerPool, err := pgxpool.NewWithConfig(startCtx, listenerConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("create River analysis listener pool: %w", err)
	}
	workers := river.NewWorkers()
	river.AddWorker(workers, &bootstrapWorker{})
	if register != nil {
		register(workers)
	}
	driver := riverdatabasesql.NewWithPgxListener(database, listenerPool)
	client, err := river.NewClient(driver, &river.Config{
		Workers: workers,
		Queues:  map[string]river.QueueConfig{service.SourceAnalysisQueue: {MaxWorkers: maxWorkers}},
		// This partial worker registry does not own infrastructure periodic jobs.
		LeaderElectionDisabled: true,
	})
	if err != nil {
		listenerPool.Close()
		return nil, nil, fmt.Errorf("create River analysis consumer: %w", err)
	}
	if err := startCtx.Err(); err != nil {
		listenerPool.Close()
		return nil, nil, fmt.Errorf("start River analysis consumer: %w", err)
	}
	if err := client.Start(lifetimeCtx); err != nil {
		listenerPool.Close()
		return nil, nil, fmt.Errorf("start River analysis consumer: %w", err)
	}
	return client, listenerPool, nil
}

func prepareWithWorkers(ctx context.Context, databaseURL string, database *sql.DB, register func(*river.Workers), capacity WorkerCapacity, periodicJobs ...*river.PeriodicJob) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	if database == nil {
		return nil, nil, fmt.Errorf("start River: database pool is required")
	}
	listenerConfig, err := newListenerConfig(databaseURL)
	if err != nil {
		return nil, nil, err
	}
	listenerPool, err := pgxpool.NewWithConfig(ctx, listenerConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("create River listener pool: %w", err)
	}
	driver := riverdatabasesql.NewWithPgxListener(database, listenerPool)
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		listenerPool.Close()
		return nil, nil, fmt.Errorf("create River migrator: %w", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		listenerPool.Close()
		return nil, nil, fmt.Errorf("apply River migrations: %w", err)
	}
	workers := river.NewWorkers()
	river.AddWorker(workers, &bootstrapWorker{})
	if register != nil {
		register(workers)
	}
	queues := map[string]river.QueueConfig{
		GenreCatalogQueue:                       {MaxWorkers: 1},
		MatchingLocalRecheckQueue:               {MaxWorkers: 1},
		MatchingReviewQueue:                     {MaxWorkers: 1},
		persistence.MatchingLocalQueue:          {MaxWorkers: 1},
		persistence.MaintenanceQueue:            {MaxWorkers: 1},
		PipelineDispatchQueue:                   {MaxWorkers: 1},
		service.SourceScanQueue:                 {MaxWorkers: 1},
		publication.Queue:                       {MaxWorkers: 1},
		publication.AssetsQueue:                 {MaxWorkers: 1},
		persistence.PublicationAutoAlbumQueue:   {MaxWorkers: 1},
		service.LibraryArtworkQueue:             {MaxWorkers: 1},
		service.LibraryArtistPhotoQueue:         {MaxWorkers: 2},
		service.LibraryReleaseCoversQueue:       {MaxWorkers: 1},
		service.ProviderFetchQueue:              {MaxWorkers: 1},
		service.MusicBrainzSelfHostedFetchQueue: {MaxWorkers: capacity.MusicBrainzSelfHosted},
		service.AcoustIDFetchQueue:              {MaxWorkers: 1},
		service.ToolsOperationQueue:             {MaxWorkers: 1},
		service.SourceAnalysisQueue:             {MaxWorkers: capacity.SourceAnalysis},
	}
	client, err := river.NewClient(driver, &river.Config{
		Workers:      workers,
		Queues:       queues,
		Middleware:   []rivertype.Middleware{requireConfiguredQueue(queues)},
		PeriodicJobs: periodicJobs,
	})
	if err != nil {
		listenerPool.Close()
		return nil, nil, fmt.Errorf("create River client: %w", err)
	}
	return client, listenerPool, nil
}

// River accepts insertions into queues with no consumer. Reject those before
// writing a job, so missing routing also rolls back the enclosing operation.
func requireConfiguredQueue(queues map[string]river.QueueConfig) river.JobInsertMiddlewareFunc {
	return func(
		ctx context.Context,
		jobs []*rivertype.JobInsertParams,
		insert func(context.Context) ([]*rivertype.JobInsertResult, error),
	) ([]*rivertype.JobInsertResult, error) {
		for _, job := range jobs {
			if _, ok := queues[job.Queue]; !ok {
				return nil, fmt.Errorf("no River worker pool for job %q in queue %q", job.Kind, job.Queue)
			}
		}
		return insert(ctx)
	}
}

func newListenerConfig(databaseURL string) (*pgxpool.Config, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse River listener configuration: %w", err)
	}
	config.MinConns = 0
	config.MaxConns = 1
	return config, nil
}
