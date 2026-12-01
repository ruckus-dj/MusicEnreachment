package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type matchingLocalRecheckFetchRunner interface {
	ExecuteMatchingLocalRecheckFetch(context.Context, service.MatchingLocalRecheckFetchArgs) error
}

// MatchingLocalRecheckFetchWorker performs only the MusicBrainz retrieval for
// one Local recheck on the captured public/self-hosted provider queue. It never
// scores or settles the layout.
type MatchingLocalRecheckFetchWorker struct {
	river.WorkerDefaults[service.MatchingLocalRecheckFetchArgs]
	runner matchingLocalRecheckFetchRunner
}

func NewMatchingLocalRecheckFetchWorker(runner matchingLocalRecheckFetchRunner) *MatchingLocalRecheckFetchWorker {
	return &MatchingLocalRecheckFetchWorker{runner: runner}
}

// A complete rate-limited artist browse can exceed River's default deadline.
// Keep a finite timeout so the River rescuer can recover an abandoned delivery.
func (*MatchingLocalRecheckFetchWorker) Timeout(*river.Job[service.MatchingLocalRecheckFetchArgs]) time.Duration {
	return 30 * time.Minute
}

func (worker *MatchingLocalRecheckFetchWorker) Work(ctx context.Context, job *river.Job[service.MatchingLocalRecheckFetchArgs]) error {
	if worker == nil || worker.runner == nil || job == nil {
		return fmt.Errorf("local matching recheck provider fetch worker is unavailable")
	}
	return worker.runner.ExecuteMatchingLocalRecheckFetch(ctx, job.Args)
}

var _ river.Worker[service.MatchingLocalRecheckFetchArgs] = (*MatchingLocalRecheckFetchWorker)(nil)

type matchingLocalRecheckSettlementRunner interface {
	ExecuteMatchingLocalRecheckSettlement(context.Context, service.MatchingLocalRecheckSettlementArgs) error
}

// MatchingLocalRecheckSettlementWorker resumes scoring and settlement on the
// matching-local-recheck queue after the provider retrieval is durable.
type MatchingLocalRecheckSettlementWorker struct {
	river.WorkerDefaults[service.MatchingLocalRecheckSettlementArgs]
	runner matchingLocalRecheckSettlementRunner
}

func NewMatchingLocalRecheckSettlementWorker(runner matchingLocalRecheckSettlementRunner) *MatchingLocalRecheckSettlementWorker {
	return &MatchingLocalRecheckSettlementWorker{runner: runner}
}

func (*MatchingLocalRecheckSettlementWorker) Timeout(*river.Job[service.MatchingLocalRecheckSettlementArgs]) time.Duration {
	return matchingLocalRecheckLocalTimeout
}

func (worker *MatchingLocalRecheckSettlementWorker) Work(ctx context.Context, job *river.Job[service.MatchingLocalRecheckSettlementArgs]) error {
	if worker == nil || worker.runner == nil || job == nil {
		return fmt.Errorf("local matching recheck settlement worker is unavailable")
	}
	return worker.runner.ExecuteMatchingLocalRecheckSettlement(ctx, job.Args)
}

var _ river.Worker[service.MatchingLocalRecheckSettlementArgs] = (*MatchingLocalRecheckSettlementWorker)(nil)
