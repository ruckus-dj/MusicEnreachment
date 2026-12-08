package jobfixture

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
)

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
	return PrepareWithWorkersAndCapacity(ctx, databaseURL, database, register, jobs.WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 1}, periodicJobs...)
}

func PrepareWithWorkersAndCapacity(ctx context.Context, databaseURL string, database *sql.DB, register func(*river.Workers), capacity jobs.WorkerCapacity, periodicJobs ...*river.PeriodicJob) (*river.Client[*sql.Tx], *pgxpool.Pool, error) {
	if capacity.SourceAnalysis < 1 {
		return nil, nil, fmt.Errorf("source file concurrency must be positive")
	}
	if capacity.MusicBrainzSelfHosted < 1 {
		return nil, nil, fmt.Errorf("self-hosted MusicBrainz concurrency must be positive")
	}
	return jobs.PrepareWithWorkerLimits(ctx, databaseURL, database, register, jobs.NewQueueWorkerLimits(capacity), periodicJobs...)
}
