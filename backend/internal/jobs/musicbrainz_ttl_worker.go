package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

type MusicBrainzTTLSweepArgs struct{}

func (MusicBrainzTTLSweepArgs) Kind() string { return "musicbrainz_ttl_sweep_v1" }

type musicBrainzTTLSweeper interface {
	Sweep(context.Context) error
	ScheduleCatalogSearches(context.Context) error
}

type MusicBrainzTTLSweepWorker struct {
	river.WorkerDefaults[MusicBrainzTTLSweepArgs]
	sweeper musicBrainzTTLSweeper
}

func NewMusicBrainzTTLSweepWorker(sweeper musicBrainzTTLSweeper) *MusicBrainzTTLSweepWorker {
	return &MusicBrainzTTLSweepWorker{sweeper: sweeper}
}

func (worker *MusicBrainzTTLSweepWorker) Work(ctx context.Context, job *river.Job[MusicBrainzTTLSweepArgs]) error {
	if worker == nil || worker.sweeper == nil || job == nil {
		return errors.New("MusicBrainz TTL sweep worker is unavailable")
	}
	err := worker.sweeper.Sweep(ctx)
	if ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	return errors.Join(err, worker.sweeper.ScheduleCatalogSearches(ctx))
}

func NewMusicBrainzTTLSweepPeriodicJob() *river.PeriodicJob {
	return river.NewPeriodicJob(river.PeriodicInterval(time.Minute), func() (river.JobArgs, *river.InsertOpts) {
		return MusicBrainzTTLSweepArgs{}, &river.InsertOpts{
			Queue: PipelineDispatchQueue,
			UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
				rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
				rivertype.JobStateRetryable, rivertype.JobStateScheduled,
			}},
		}
	}, &river.PeriodicJobOpts{ID: "musicbrainz-ttl-sweep", RunOnStart: true})
}
