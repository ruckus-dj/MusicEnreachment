package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync/atomic"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// QueueWorkerLimits is consumed by one River client in this process. It changes
// the number of jobs claimed, not how many already-claimed jobs may finish.
type QueueWorkerLimits struct {
	sourceAnalysis   atomic.Int32
	checkMusicBrainz func(context.Context) error
	selfHostedMode   atomic.Bool
	background       atomic.Pointer[map[string]int]
	backlogged       map[string]*atomic.Bool
	change           atomic.Pointer[func()]
}

func NewQueueWorkerLimits(capacity WorkerCapacity) *QueueWorkerLimits {
	limits := &QueueWorkerLimits{checkMusicBrainz: capacity.CheckMusicBrainz, backlogged: make(map[string]*atomic.Bool)}
	limits.selfHostedMode.Store(capacity.MusicBrainzUsesSelfHosted)
	limits.SetSourceAnalysis(capacity.SourceAnalysis)
	limits.ApplyBackgroundLoad(capacity.QueueWorkers, capacity.MusicBrainzSelfHosted)
	for queue := range *limits.background.Load() {
		limits.backlogged[queue] = new(atomic.Bool)
	}
	limits.backlogged[service.SourceAnalysisQueue] = new(atomic.Bool)
	return limits
}

func (l *QueueWorkerLimits) SetSourceAnalysis(limit int) {
	l.sourceAnalysis.Store(int32(limit))
	l.signalChange()
}

func (l *QueueWorkerLimits) ApplyBackgroundLoad(queueWorkers map[string]int, selfHosted int) {
	limits := settings.DefaultBackgroundLoadSettings().QueueWorkers
	for queue := range limits {
		if value, ok := queueWorkers[queue]; ok {
			limits[queue] = value
		}
	}
	limits[persistence.MusicBrainzFetchQueue] = selfHosted
	l.background.Store(&limits)
	l.signalChange()
}

// SetMusicBrainzSelfHosted changes future claims in the one MusicBrainz queue.
// Each request still uses the transport policy for its actual destination.
func (l *QueueWorkerLimits) SetMusicBrainzSelfHosted(enabled bool) {
	if l.selfHostedMode.Swap(enabled) != enabled {
		l.signalChange()
	}
}

// SetChangeObserver installs a wake-up for changes to process-local limits.
func (l *QueueWorkerLimits) SetChangeObserver(observer func()) {
	if l == nil {
		return
	}
	if observer == nil {
		l.change.Store(nil)
		return
	}
	l.change.Store(&observer)
}

func (l *QueueWorkerLimits) signalChange() {
	if l == nil {
		return
	}
	if observer := l.change.Load(); observer != nil {
		(*observer)()
	}
}

// PipelineQueueLimits returns the stages and provider queues relevant to an
// operator. Transport-only providers and coordinators are reported separately.
func (l *QueueWorkerLimits) PipelineQueueLimits() []service.PipelineQueueLimit {
	queues := configuredQueues()
	limits := make([]service.PipelineQueueLimit, 0, len(queues))
	for name, config := range queues {
		limit := config.MaxWorkers
		if effective, adjustable := l.limit(name); adjustable {
			limit = effective
		}
		limits = append(limits, service.PipelineQueueLimit{Name: name, Limit: limit})
	}
	sort.Slice(limits, func(left, right int) bool { return limits[left].Name < limits[right].Name })
	return limits
}

func (l *QueueWorkerLimits) limit(queue string) (int, bool) {
	if queue == service.SourceAnalysisQueue {
		return int(l.sourceAnalysis.Load()), true
	}
	if queue == persistence.MusicBrainzFetchQueue && !l.selfHostedMode.Load() {
		return 1, true
	}
	limit, ok := (*l.background.Load())[queue]
	return limit, ok
}

func (l *QueueWorkerLimits) configureQueues(queues map[string]river.QueueConfig) error {
	setCeiling := func(queue string, limit int) error {
		config, exists := queues[queue]
		if !exists || limit < 1 || limit > settings.MaxBackgroundWorkers {
			return fmt.Errorf("invalid worker limit %d for queue %q", limit, queue)
		}
		config.MaxWorkers = settings.MaxBackgroundWorkers
		queues[queue] = config
		return nil
	}
	if err := setCeiling(service.SourceAnalysisQueue, int(l.sourceAnalysis.Load())); err != nil {
		return err
	}
	for queue, limit := range *l.background.Load() {
		if err := setCeiling(queue, limit); err != nil {
			return err
		}
	}
	return nil
}

// The stock River pilot delegates fetching to its driver executor. Adapt this
// boundary rather than blocking inside Work: unclaimed jobs stay available in
// PostgreSQL without attempts, executors, or goroutines.
type queueCapacityDriver struct {
	*riverdatabasesql.Driver
	limits *QueueWorkerLimits
}

func (d *queueCapacityDriver) GetExecutor() riverdriver.Executor {
	return &queueCapacityExecutor{
		Executor: &riverChangeExecutor{Executor: d.Driver.GetExecutor()},
		limits:   d.limits,
	}
}

func (d *queueCapacityDriver) UnwrapExecutor(tx *sql.Tx) riverdriver.ExecutorTx {
	return wrapRiverChangeTx(d.Driver.UnwrapExecutor(tx))
}

type queueCapacityExecutor struct {
	riverdriver.Executor
	limits *QueueWorkerLimits
}

func (e *queueCapacityExecutor) JobGetAvailable(
	ctx context.Context,
	params *riverdriver.JobGetAvailableParams,
) (*riverdriver.JobGetAvailableResult, error) {
	limit, adjustable := e.limits.limit(params.Queue)
	if !adjustable {
		return e.Executor.JobGetAvailable(ctx, params)
	}

	// River v0.49 sends MaxToLock = producer MaxWorkers - active jobs. This
	// producer serializes fetches, so the count also accounts for jobs already
	// admitted but not yet executing. A fetch that read the old limit before
	// a save may finish; every subsequent fetch sees the new limit. Normal
	// River notifications and fetch polling wake the queue on an increase.
	active := settings.MaxBackgroundWorkers - params.MaxToLock
	free := limit - active
	if free <= 0 {
		e.limits.backlogged[params.Queue].Store(true)
		return &riverdriver.JobGetAvailableResult{}, nil
	}
	// Leave disabled deliveries unclaimed, including public single-slot jobs.
	if params.Queue == persistence.MusicBrainzFetchQueue && e.limits.checkMusicBrainz != nil {
		err := e.limits.checkMusicBrainz(ctx)
		if errors.Is(err, persistence.ErrCatalogDisabled) {
			return &riverdriver.JobGetAvailableResult{}, nil
		}
		if err != nil {
			return nil, err
		}
	}
	bounded := *params
	bounded.MaxToLock = min(params.MaxToLock, free)
	if params.Queue == persistence.MusicBrainzFetchQueue && limit > 1 {
		result, err := e.claimMusicBrainz(ctx, bounded)
		if err == nil {
			// A background delivery may still be waiting even when the last
			// protected slot was left free.
			e.limits.backlogged[params.Queue].Store(len(result.Jobs) >= bounded.MaxToLock-1)
		}
		return result, err
	}
	result, err := e.Executor.JobGetAvailable(ctx, &bounded)
	if err == nil && result != nil {
		e.limits.backlogged[params.Queue].Store(len(result.Jobs)+len(result.DecodeErrors) == bounded.MaxToLock)
	}
	return result, err
}

// Required retrieval and explicit checks may use every slot. The catalog
// backlog shares the same queue but can only fill capacity below that ceiling.
// Claim both batches atomically so a failed second claim cannot strand jobs.
func (e *queueCapacityExecutor) claimMusicBrainz(
	ctx context.Context,
	params riverdriver.JobGetAvailableParams,
) (*riverdriver.JobGetAvailableResult, error) {
	required := params
	required.Kind = persistence.MusicBrainzForegroundJobKinds()
	if params.Kind != nil {
		required.Kind = slices.DeleteFunc(required.Kind, func(kind string) bool {
			return !slices.Contains(params.Kind, kind)
		})
	}
	if params.MaxToLock == 1 {
		return e.Executor.JobGetAvailable(ctx, &required)
	}

	tx, err := e.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, err := tx.JobGetAvailable(ctx, &required)
	if err != nil {
		return nil, err
	}
	params.MaxToLock -= len(result.Jobs) + 1
	if params.MaxToLock > 0 {
		background, err := tx.JobGetAvailable(ctx, &params)
		if err != nil {
			return nil, err
		}
		result.Jobs = append(result.Jobs, background.Jobs...)
		if result.DecodeErrors == nil {
			result.DecodeErrors = background.DecodeErrors
		} else {
			maps.Copy(result.DecodeErrors, background.DecodeErrors)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result, nil
}
