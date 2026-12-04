package jobs

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type sourceAnalysisRootAdmitter interface {
	AdmitPending(context.Context, uuid.UUID) (*persistence.Operation, error)
}

type sourceAnalysisWakeGuard interface {
	RunInlineWork(context.Context, func(context.Context) error) error
}

type SourceAnalysisRootWakeWorker struct {
	river.WorkerDefaults[persistence.SourceAnalysisRootWakeArgs]
	admitter sourceAnalysisRootAdmitter
	guard    sourceAnalysisWakeGuard
}

func NewSourceAnalysisRootWakeWorker(admitter sourceAnalysisRootAdmitter, guards ...sourceAnalysisWakeGuard) *SourceAnalysisRootWakeWorker {
	worker := &SourceAnalysisRootWakeWorker{admitter: admitter}
	if len(guards) == 1 {
		worker.guard = guards[0]
	}
	return worker
}

func (worker *SourceAnalysisRootWakeWorker) Work(ctx context.Context, job *river.Job[persistence.SourceAnalysisRootWakeArgs]) error {
	if worker.guard == nil {
		return errors.New("source analysis root wake admission guard is unavailable")
	}
	return worker.guard.RunInlineWork(ctx, func(ctx context.Context) error {
		_, err := worker.admitter.AdmitPending(ctx, job.Args.RootID)
		return err
	})
}
