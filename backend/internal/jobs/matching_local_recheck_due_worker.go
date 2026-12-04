package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

const MatchingLocalRecheckQueue = service.MatchingLocalRecheckQueue
const matchingLocalRecheckLocalTimeout = 10 * time.Minute

type matchingLocalRecheckDueRunner interface {
	RunMatchingLocalRecheckDue(context.Context, uuid.UUID, time.Time) error
}

// MatchingLocalRecheckDueWorker dispatches exactly one scheduled due version.
type MatchingLocalRecheckDueWorker struct {
	river.WorkerDefaults[persistence.MatchingLocalRecheckDueArgs]
	runner matchingLocalRecheckDueRunner
}

func NewMatchingLocalRecheckDueWorker(runner matchingLocalRecheckDueRunner) *MatchingLocalRecheckDueWorker {
	return &MatchingLocalRecheckDueWorker{runner: runner}
}

func (*MatchingLocalRecheckDueWorker) Timeout(*river.Job[persistence.MatchingLocalRecheckDueArgs]) time.Duration {
	return matchingLocalRecheckLocalTimeout
}

func (worker *MatchingLocalRecheckDueWorker) Work(ctx context.Context, job *river.Job[persistence.MatchingLocalRecheckDueArgs]) error {
	if worker == nil || worker.runner == nil || job == nil {
		return fmt.Errorf("local matching recheck due worker is unavailable")
	}
	return worker.runner.RunMatchingLocalRecheckDue(ctx, job.Args.RecheckID, job.Args.DueAt)
}

var _ river.Worker[persistence.MatchingLocalRecheckDueArgs] = (*MatchingLocalRecheckDueWorker)(nil)
