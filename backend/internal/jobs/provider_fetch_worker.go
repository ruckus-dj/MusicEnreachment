package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type ProviderFetchWorker struct {
	river.WorkerDefaults[service.ProviderFetchOperationArgs]
	fetch      *service.ProviderFetchService
	operations *service.Operations
}

func NewProviderFetchWorker(fetch *service.ProviderFetchService, operations *service.Operations) *ProviderFetchWorker {
	return &ProviderFetchWorker{fetch: fetch, operations: operations}
}

func (*ProviderFetchWorker) Timeout(job *river.Job[service.ProviderFetchOperationArgs]) time.Duration {
	if job.Args.Discography {
		// A complete discography can span many provider pages and exceed River's
		// default deadline. Cancellation and shutdown still propagate through ctx.
		return -1
	}
	if job.Queue == service.AcoustIDFetchQueue {
		// Leave room for the provider's cooldown, without exceeding the
		// five-minute provider delivery lease.
		return 4 * time.Minute
	}
	// One delivery covers admission, one HTTP request and settlement.
	// The operation keeps its original deadline across successor jobs.
	return 3 * time.Minute
}

func (worker *ProviderFetchWorker) Work(ctx context.Context, job *river.Job[service.ProviderFetchOperationArgs]) error {
	if worker.fetch == nil || worker.operations == nil || job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil {
		return fmt.Errorf("provider fetch worker is not configured")
	}
	return worker.fetch.ExecuteDurableOperationDelivery(ctx, worker.operations, job.Args.OperationID, job.ID, job.Attempt, job.MaxAttempts)
}

var _ river.Worker[service.ProviderFetchOperationArgs] = (*ProviderFetchWorker)(nil)
