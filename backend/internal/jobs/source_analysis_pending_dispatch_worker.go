package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const SourceAnalysisPendingDispatchJobKind = "source_analysis_pending_dispatch_v1"

type SourceAnalysisPendingDispatchArgs struct{}

func (SourceAnalysisPendingDispatchArgs) Kind() string { return SourceAnalysisPendingDispatchJobKind }

// InsertOpts keeps the periodic dispatcher off the analysis pool: it only
// admits recovery work and must not take a worker slot from analysis.
func (SourceAnalysisPendingDispatchArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: PipelineDispatchQueue}
}

type sourceAnalysisPendingRootDispatcher interface {
	DispatchPending(context.Context) error
}

type terminalScanHandoffRecovery interface {
	RecoverTerminalSourceScanHandoffs(context.Context) error
}

type SourceAnalysisPendingDispatchWorker struct {
	river.WorkerDefaults[SourceAnalysisPendingDispatchArgs]
	dispatcher sourceAnalysisPendingRootDispatcher
	recovery   terminalScanHandoffRecovery
}

func NewSourceAnalysisPendingDispatchWorker(dispatcher sourceAnalysisPendingRootDispatcher) *SourceAnalysisPendingDispatchWorker {
	return &SourceAnalysisPendingDispatchWorker{dispatcher: dispatcher}
}

func (worker *SourceAnalysisPendingDispatchWorker) WithTerminalScanRecovery(recovery terminalScanHandoffRecovery) *SourceAnalysisPendingDispatchWorker {
	worker.recovery = recovery
	return worker
}

func (worker *SourceAnalysisPendingDispatchWorker) Work(ctx context.Context, _ *river.Job[SourceAnalysisPendingDispatchArgs]) error {
	var recoveryErr error
	if worker.recovery != nil {
		recoveryErr = worker.recovery.RecoverTerminalSourceScanHandoffs(ctx)
	}
	return errors.Join(recoveryErr, worker.dispatcher.DispatchPending(ctx))
}

func NewSourceAnalysisPendingDispatchPeriodicJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(time.Minute),
		func() (river.JobArgs, *river.InsertOpts) {
			return SourceAnalysisPendingDispatchArgs{}, &river.InsertOpts{UniqueOpts: river.UniqueOpts{
				ByArgs: true,
				ByState: []rivertype.JobState{
					rivertype.JobStateAvailable,
					rivertype.JobStatePending,
					rivertype.JobStateRunning,
					rivertype.JobStateRetryable,
					rivertype.JobStateScheduled,
				},
			}}
		},
		&river.PeriodicJobOpts{ID: "source-analysis-pending-dispatch", RunOnStart: true},
	)
}
