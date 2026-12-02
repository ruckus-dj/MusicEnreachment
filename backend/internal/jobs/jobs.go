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

// WorkerCapacity holds the effective limits loaded before River starts.
type WorkerCapacity struct {
	SourceAnalysis        int
	MusicBrainzSelfHosted int
	QueueWorkers          map[string]int
}

func PrepareWithWorkersAndCapacity(ctx context.Context, databaseURL string, database *sql.DB, register func(*river.Workers), capacity WorkerCapacity, periodicJobs ...*river.PeriodicJob) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	if capacity.SourceAnalysis < 1 {
		return nil, nil, fmt.Errorf("source file concurrency must be positive")
	}
	if capacity.MusicBrainzSelfHosted < 1 {
		return nil, nil, fmt.Errorf("self-hosted MusicBrainz concurrency must be positive")
	}
	return PrepareWithWorkerLimits(ctx, databaseURL, database, register, NewQueueWorkerLimits(capacity), periodicJobs...)
}

// PrepareWithWorkerLimits uses a single unstarted client with live queue
// admission limits. The limits must be loaded before starting the client.
func PrepareWithWorkerLimits(
	ctx context.Context,
	databaseURL string,
	database *sql.DB,
	register func(*river.Workers),
	limits *QueueWorkerLimits,
	periodicJobs ...*river.PeriodicJob,
) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	if database == nil {
		return nil, nil, fmt.Errorf("start River: database pool is required")
	}
	if limits == nil {
		return nil, nil, fmt.Errorf("start River: worker limits are required")
	}
	listenerConfig, err := newListenerConfig(databaseURL)
	if err != nil {
		return nil, nil, err
	}
	listenerPool, err := pgxpool.NewWithConfig(ctx, listenerConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("create River listener pool: %w", err)
	}
	sqlDriver := riverdatabasesql.NewWithPgxListener(database, listenerPool)
	migrator, err := rivermigrate.New(sqlDriver, nil)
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
		service.MusicBrainzSelfHostedFetchQueue: {MaxWorkers: 1},
		service.AcoustIDFetchQueue:              {MaxWorkers: 1},
		service.ToolsOperationQueue:             {MaxWorkers: 1},
		service.SourceAnalysisQueue:             {MaxWorkers: 1},
	}
	if err := limits.configureQueues(queues); err != nil {
		listenerPool.Close()
		return nil, nil, err
	}
	driver := &queueCapacityDriver{Driver: sqlDriver, limits: limits}
	client, err := river.NewClient[*sql.Tx](driver, &river.Config{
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
