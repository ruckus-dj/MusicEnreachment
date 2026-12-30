package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// BootstrapArgs keeps River startable before application jobs are introduced.
// No bootstrap jobs are scheduled automatically.
type BootstrapArgs struct{}

func (BootstrapArgs) Kind() string { return "bootstrap" }

type bootstrapWorker struct {
	river.WorkerDefaults[BootstrapArgs]
}

func (*bootstrapWorker) Work(context.Context, *river.Job[BootstrapArgs]) error { return nil }

// WorkerCapacity holds the effective limits loaded before River starts.
type WorkerCapacity struct {
	SourceAnalysis            int
	MusicBrainzSelfHosted     int
	CheckMusicBrainz          func(context.Context) error
	MusicBrainzUsesSelfHosted bool
	QueueWorkers              map[string]int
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
	queues := configuredQueues()
	if err := limits.configureQueues(queues); err != nil {
		listenerPool.Close()
		return nil, nil, err
	}
	driver := &queueCapacityDriver{Driver: sqlDriver, limits: limits}
	var client *river.Client[*sql.Tx]
	client, err = river.NewClient[*sql.Tx](driver, &river.Config{
		Workers: workers,
		Queues:  queues,
		Middleware: []rivertype.Middleware{
			requireConfiguredQueue(queues),
			diagnoseDelivery(slog.Default(), persistence.NewOperationDiagnosticStore(database)),
			musicBrainzDeliveryMiddleware(bun.NewDB(database, pgdialect.New()), func() persistence.RiverInserter { return client }),
		},
		PeriodicJobs: periodicJobs,
		// A failed operation may own a River job that River considers completed.
		// Stock age-based pruning cannot see that ownership and would break Retry.
		CancelledJobRetentionPeriod: -1,
		CompletedJobRetentionPeriod: -1,
		DiscardedJobRetentionPeriod: -1,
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
			if job.Queue == persistence.MusicBrainzFetchQueue && musicBrainzDeliveryArgs(job.Kind) == nil {
				return nil, persistence.ErrMusicBrainzDeliveryJournal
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
