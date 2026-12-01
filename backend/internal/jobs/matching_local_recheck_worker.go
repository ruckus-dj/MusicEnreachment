package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

const MatchingLocalRecheckJobKind = "matching_local_recheck_v1"
const MatchingLocalRecheckQueue = service.MatchingLocalRecheckQueue

// matchingLocalRecheckInterval bounds how long a due Local recheck waits for the
// next dispatch. Each tick processes only a bounded batch, and active-job
// uniqueness below prevents overlapping ticks.
const matchingLocalRecheckInterval = time.Minute
const matchingLocalRecheckLocalTimeout = 10 * time.Minute

type MatchingLocalRecheckArgs struct{}

func (MatchingLocalRecheckArgs) Kind() string {
	return MatchingLocalRecheckJobKind
}

type matchingLocalRecheckRunner interface {
	RunDueMatchingLocalRechecks(context.Context) error
}

type MatchingLocalRecheckWorker struct {
	river.WorkerDefaults[MatchingLocalRecheckArgs]
	runner matchingLocalRecheckRunner
}

func NewMatchingLocalRecheckWorker(runner matchingLocalRecheckRunner) *MatchingLocalRecheckWorker {
	return &MatchingLocalRecheckWorker{runner: runner}
}

func (*MatchingLocalRecheckWorker) Timeout(*river.Job[MatchingLocalRecheckArgs]) time.Duration {
	return matchingLocalRecheckLocalTimeout
}

func (worker *MatchingLocalRecheckWorker) Work(ctx context.Context, job *river.Job[MatchingLocalRecheckArgs]) error {
	if worker == nil || worker.runner == nil || job == nil {
		return fmt.Errorf("local matching recheck worker is unavailable")
	}
	return worker.runner.RunDueMatchingLocalRechecks(ctx)
}

var _ river.Worker[MatchingLocalRecheckArgs] = (*MatchingLocalRecheckWorker)(nil)

// matchingLocalRecheckInsert keeps one due-recheck tick active at a time. The
// tick dispatches provider jobs without waiting for them.
func matchingLocalRecheckInsert() (river.JobArgs, *river.InsertOpts) {
	return MatchingLocalRecheckArgs{}, &river.InsertOpts{Queue: MatchingLocalRecheckQueue, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{
		ByArgs: true,
		ByState: []rivertype.JobState{
			rivertype.JobStateAvailable,
			rivertype.JobStatePending,
			rivertype.JobStateRunning,
			rivertype.JobStateRetryable,
			rivertype.JobStateScheduled,
		},
	}}
}

func NewMatchingLocalRecheckPeriodicJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(matchingLocalRecheckInterval),
		matchingLocalRecheckInsert,
		&river.PeriodicJobOpts{ID: "matching-local-recheck", RunOnStart: true},
	)
}
