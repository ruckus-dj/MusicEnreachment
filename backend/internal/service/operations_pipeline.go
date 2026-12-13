package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

const (
	// pipelineRecentRuns bounds the run list the Operations screen reads.
	pipelineRecentRuns = 10
	// pipelineSignalCoalesce folds bursts of queue, operation, and worker
	// changes into one wake-up. The event carries no snapshot data.
	pipelineSignalCoalesce = 75 * time.Millisecond
)

// PipelineQueueLimit is one configured River pool and its live admission limit.
type PipelineQueueLimit struct {
	Name  string
	Limit int
}

// PipelineQueueLimitsSource exposes the live pool catalog. Implementations may
// change limits at runtime without rebuilding the reader.
type PipelineQueueLimitsSource interface {
	PipelineQueueLimits() []PipelineQueueLimit
}

// PipelineQueueRepository reads current River pool occupancy without claiming
// or writing jobs.
type PipelineQueueRepository interface {
	ReadPipelineQueueStates(context.Context, []string) ([]persistence.PipelineQueueState, error)
}

// PipelineRunRepository reads recent scan attempts and their read-only status.
type PipelineRunRepository interface {
	ListRecentScanPipelineRuns(context.Context, int) ([]persistence.PipelineScanRunRef, error)
	ReadScanPipelineStatusReadOnly(context.Context, uuid.UUID, int) (persistence.ScanPipelineStatus, error)
}

// PipelineCurrentErrorsRepository overlays live errors without using the
// completed run cache. A historical-only reader need not implement it.
type PipelineCurrentErrorsRepository interface {
	ReadScanPipelineCurrentErrors(context.Context, []persistence.PipelineScanRunRef) ([]persistence.ScanPipelineCurrentErrors, error)
}

// PipelineRunSnapshotRepository reads the status and live overlays for
// one exact attempt from one committed snapshot.
type PipelineRunSnapshotRepository interface {
	ReadScanPipelineAttemptSnapshot(context.Context, uuid.UUID, int) (persistence.ScanPipelineAttemptSnapshot, error)
}

// The production reader must not fall back to the separate legacy reads.
var _ PipelineRunSnapshotRepository = (*persistence.SourceInventoryRepository)(nil)

// PipelineRunning is one job holding a pool slot.
type PipelineRunning struct {
	Kind           string
	OperationID    *uuid.UUID
	ProviderState  string
	ExecutionStage string
}

// PipelinePool is one River queue's current state.
type PipelinePool struct {
	Name    string
	Busy    int
	Limit   int
	Ready   int
	Running []PipelineRunning
}

// PipelineSubprocesses is the shared heavy-tool budget.
type PipelineSubprocesses struct {
	Busy  int
	Limit int
}

// PipelineStage reports one automatic stage of a scan attempt.
type PipelineStage struct {
	Name                            string
	Pending                         int
	Errors                          int
	CurrentErrors                   *int
	Workload                        *persistence.ScanPipelineWorkload
	Retry                           *persistence.ScanPipelineRetrySummary
	Manual                          int
	ArtworkFailures                 []persistence.ScanPipelineArtworkFailure
	ArtworkFailuresTruncated        bool
	CurrentArtworkFailures          []persistence.ScanPipelineArtworkFailure
	CurrentArtworkFailuresTruncated bool
	LyricsFailures                  []persistence.ScanPipelineLyricsFailure
	LyricsFailuresTruncated         bool
	ManualFailures                  []persistence.ScanPipelinePublicationManualFailure
	ManualFailuresTruncated         bool
}

// PipelineRun is one recent scan attempt. FinishedAt is set only after the
// automatic work has settled.
type PipelineRun struct {
	ScanID     uuid.UUID
	Attempt    int
	Target     string
	FinishedAt *time.Time
	Stages     []PipelineStage
}

// OperationsPipelineSnapshot is the read-only Operations dashboard payload.
type OperationsPipelineSnapshot struct {
	Pools                        []PipelinePool
	Subprocesses                 PipelineSubprocesses
	Runs                         []PipelineRun
	AutomaticPublicationOutcomes []persistence.AutomaticPublicationOutcome
	ScheduledRetries             []persistence.PipelineDetachedDelivery
	RecentDeliveryFailures       []persistence.PipelineDetachedDelivery
}

type pipelineRunKey struct {
	scanID  uuid.UUID
	attempt int
}

// OperationsPipeline builds the Operations dashboard snapshot and fans out
// coalesced wake-ups. It owns no polling loop: callers notify it on committed
// queue, operation, worker, and subprocess changes.
type OperationsPipeline struct {
	queues           PipelineQueueRepository
	runs             PipelineRunRepository
	limits           PipelineQueueLimitsSource
	subprocesses     func() (busy, limit int)
	coordinatorPools func() []PipelinePool
	recentRuns       int
	events           *pipelineEvents

	completedMu   sync.Mutex
	completedRuns map[pipelineRunKey]persistence.ScanPipelineStatus
}

// WithCoordinatorPools includes the process-local pools alongside River
// queues. Configure the reader once, before serving requests.
func (pipeline *OperationsPipeline) WithCoordinatorPools(read func() []PipelinePool) *OperationsPipeline {
	pipeline.coordinatorPools = read
	return pipeline
}

// NewOperationsPipeline constructs the dashboard reader. The subprocess
// callback reports the shared ffmpeg/ffprobe/fpcalc limiter.
func NewOperationsPipeline(
	queues PipelineQueueRepository,
	runs PipelineRunRepository,
	limits PipelineQueueLimitsSource,
	subprocesses func() (busy, limit int),
) *OperationsPipeline {
	if subprocesses == nil {
		subprocesses = func() (int, int) { return 0, 0 }
	}
	return &OperationsPipeline{
		queues: queues, runs: runs, limits: limits, subprocesses: subprocesses,
		recentRuns: pipelineRecentRuns, events: newPipelineEvents(),
		completedRuns: make(map[pipelineRunKey]persistence.ScanPipelineStatus),
	}
}

// Read returns one bounded, read-only snapshot. It never freezes the scan
// pipeline ledger or claims River work.
func (pipeline *OperationsPipeline) Read(ctx context.Context) (OperationsPipelineSnapshot, error) {
	if pipeline == nil || pipeline.queues == nil || pipeline.runs == nil || pipeline.limits == nil {
		return OperationsPipelineSnapshot{}, fmt.Errorf("operations pipeline is unavailable")
	}
	limits := pipeline.limits.PipelineQueueLimits()
	names := make([]string, 0, len(limits))
	for _, limit := range limits {
		names = append(names, limit.Name)
	}
	var snapshot persistence.PipelineQueueSnapshot
	var err error
	if reader, ok := pipeline.queues.(interface {
		ReadPipelineQueueSnapshot(context.Context, []string) (persistence.PipelineQueueSnapshot, error)
	}); ok {
		snapshot, err = reader.ReadPipelineQueueSnapshot(ctx, names)
	} else {
		snapshot.Queues, err = pipeline.queues.ReadPipelineQueueStates(ctx, names)
	}
	if err != nil {
		return OperationsPipelineSnapshot{}, err
	}
	stateByName := make(map[string]persistence.PipelineQueueState, len(snapshot.Queues))
	for _, state := range snapshot.Queues {
		stateByName[state.Name] = state
	}
	pools := make([]PipelinePool, 0, len(limits))
	for _, limit := range limits {
		state := stateByName[limit.Name]
		pool := PipelinePool{
			Name: limit.Name, Busy: state.Busy, Limit: limit.Limit, Ready: state.Ready,
			Running: make([]PipelineRunning, 0, len(state.Running)),
		}
		for _, job := range state.Running {
			pool.Running = append(pool.Running, PipelineRunning{
				Kind: job.Kind, OperationID: job.OperationID,
				ProviderState:  pipelineProviderState(job),
				ExecutionStage: pipelineExecutionStage(job),
			})
		}
		pools = append(pools, pool)
	}
	if pipeline.coordinatorPools != nil {
		pools = append(pools, pipeline.coordinatorPools()...)
	}

	busy, limit := pipeline.subprocesses()
	runs, err := pipeline.readRuns(ctx)
	if err != nil {
		return OperationsPipelineSnapshot{}, err
	}
	var outcomes []persistence.AutomaticPublicationOutcome
	if reader, ok := pipeline.queues.(interface {
		ListRecentAutomaticPublicationOutcomes(context.Context) ([]persistence.AutomaticPublicationOutcome, error)
	}); ok {
		outcomes, err = reader.ListRecentAutomaticPublicationOutcomes(ctx)
		if err != nil {
			return OperationsPipelineSnapshot{}, err
		}
	}
	var retries, failures []persistence.PipelineDetachedDelivery
	for _, delivery := range snapshot.DetachedDeliveries {
		if delivery.RetryScheduledAt != nil {
			retries = append(retries, delivery)
		} else {
			failures = append(failures, delivery)
		}
	}
	return OperationsPipelineSnapshot{
		Pools: pools, Subprocesses: PipelineSubprocesses{Busy: busy, Limit: limit}, Runs: runs,
		AutomaticPublicationOutcomes: outcomes, ScheduledRetries: retries, RecentDeliveryFailures: failures,
	}, nil
}

func (pipeline *OperationsPipeline) readRuns(ctx context.Context) ([]PipelineRun, error) {
	refs, err := pipeline.runs.ListRecentScanPipelineRuns(ctx, pipeline.recentRuns)
	if err != nil {
		return nil, err
	}
	reader, exact := pipeline.runs.(PipelineRunSnapshotRepository)
	currentByRun := make(map[pipelineRunKey]persistence.ScanPipelineCurrentErrors, len(refs))
	// Legacy fixtures can still report optional current errors without a
	// combined reader. They never supply workload.
	if currentReader, ok := pipeline.runs.(PipelineCurrentErrorsRepository); !exact && ok && len(refs) != 0 {
		current, err := currentReader.ReadScanPipelineCurrentErrors(ctx, refs)
		if err != nil {
			return nil, err
		}
		for _, row := range current {
			currentByRun[pipelineRunKey{scanID: row.ScanID, attempt: row.Attempt}] = row
		}
	}
	runs := make([]PipelineRun, 0, len(refs))
	for _, ref := range refs {
		key := pipelineRunKey{scanID: ref.ScanID, attempt: ref.Attempt}
		var row persistence.ScanPipelineAttemptSnapshot
		var err error
		if exact {
			row, err = reader.ReadScanPipelineAttemptSnapshot(ctx, ref.ScanID, ref.Attempt)
			if err == nil {
				// Cache only completed historical status, never the live overlays.
				row.Status = pipeline.rememberCompletedStatus(key, row.Status)
			}
		} else {
			row.Status, err = pipeline.readRunStatus(ctx, ref.ScanID, ref.Attempt)
			row.CurrentErrors = currentByRun[key]
		}
		if errors.Is(err, sql.ErrNoRows) {
			// A terminal operation may be deleted between the run list and its
			// status read. It is no longer a current dashboard row.
			continue
		}
		if err != nil {
			return nil, err
		}
		runs = append(runs, PipelineRun{
			ScanID: ref.ScanID, Attempt: ref.Attempt, Target: ref.Target,
			FinishedAt: row.Status.FinishedAt,
			Stages:     pipelineRunStages(row),
		})
	}
	return runs, nil
}

func (pipeline *OperationsPipeline) readRunStatus(ctx context.Context, scanID uuid.UUID, attempt int) (persistence.ScanPipelineStatus, error) {
	key := pipelineRunKey{scanID: scanID, attempt: attempt}
	pipeline.completedMu.Lock()
	cached, ok := pipeline.completedRuns[key]
	pipeline.completedMu.Unlock()
	if ok {
		return cached, nil
	}

	status, err := pipeline.runs.ReadScanPipelineStatusReadOnly(ctx, scanID, attempt)
	if err != nil || status.FinishedAt == nil {
		return status, err
	}
	return pipeline.rememberCompletedStatus(key, status), nil
}

func (pipeline *OperationsPipeline) rememberCompletedStatus(key pipelineRunKey, status persistence.ScanPipelineStatus) persistence.ScanPipelineStatus {
	// Preserve the historical projection of a settled run. The current
	// workload, current errors, retry summary, and target label are never cached here.
	pipeline.completedMu.Lock()
	defer pipeline.completedMu.Unlock()
	if cached, ok := pipeline.completedRuns[key]; ok {
		return cached
	}
	if status.FinishedAt == nil {
		return status
	}
	if len(pipeline.completedRuns) >= 2*pipeline.recentRuns {
		for evicted := range pipeline.completedRuns {
			delete(pipeline.completedRuns, evicted)
			break
		}
	}
	pipeline.completedRuns[key] = status
	return status
}

func pipelineRunStages(row persistence.ScanPipelineAttemptSnapshot) []PipelineStage {
	status, current := row.Status, row.CurrentErrors
	scanPending, scanErrors := 0, 0
	if status.ScanFinishedAt == nil {
		scanPending = 1
	}
	if status.ScanSafeError != nil {
		scanErrors = 1
	}
	groupingPending := 0
	if status.GroupingPending {
		groupingPending = 1
	}
	stages := []PipelineStage{
		{Name: "scan", Pending: scanPending, Errors: scanErrors, CurrentErrors: current.Scan},
		{Name: "analysis", Pending: status.Pending, Errors: status.Failed, CurrentErrors: current.Analysis},
		{Name: "grouping", Pending: groupingPending, CurrentErrors: current.Grouping},
		{
			Name: "matching", Pending: status.Matching.Pending, Errors: status.Matching.TerminalErrors,
			CurrentErrors: current.Matching, Manual: status.Matching.ManualRequired,
		},
		{
			Name: "publication", Pending: status.Publication.Pending, Errors: status.Publication.TerminalErrors,
			CurrentErrors: current.Publication, Manual: status.Publication.ManualRequired,
			ArtworkFailures: status.ArtworkFailures, ArtworkFailuresTruncated: status.ArtworkFailuresTruncated,
			CurrentArtworkFailures: current.ArtworkFailures, CurrentArtworkFailuresTruncated: current.ArtworkFailuresTruncated,
			LyricsFailures: status.LyricsFailures, LyricsFailuresTruncated: status.LyricsFailuresTruncated,
			ManualFailures: status.ManualFailures, ManualFailuresTruncated: status.ManualFailuresTruncated,
		},
	}
	for i := range stages {
		if workload, measured := row.Workload[stages[i].Name]; measured {
			stages[i].Workload = &workload
		}
		if retry, confirmed := row.Retries[stages[i].Name]; confirmed {
			stages[i].Retry = &retry
		}
	}
	return stages
}

func pipelineProviderState(job persistence.PipelineQueueRunning) string {
	if job.OperationID != nil && isPipelineProviderKind(job.OperationKind) {
		if job.OperationState != "queued" && job.OperationState != "running" {
			return ""
		}
		delivery := provideractivity.Delivery{
			OperationID: *job.OperationID, RiverJobID: job.JobID, Attempt: job.Attempt, ExecutionEpoch: job.ProviderEpoch,
		}
		if stage, ok := provideractivity.CurrentStage(delivery); ok {
			return string(stage)
		}
	}
	// Report only a stage confirmed by the delivery itself. A queued or running
	// provider job without a recorded stage has no known wait reason.
	if job.AttemptedAt != nil {
		delivery := provideractivity.JobDelivery(job.JobID, job.Attempt, *job.AttemptedAt)
		if stage, ok := provideractivity.CurrentStage(delivery); ok {
			return string(stage)
		}
	}
	return ""
}

func isPipelineProviderKind(kind string) bool {
	return kind == "provider_acoustid_lookup" || strings.HasPrefix(kind, "provider_")
}

func pipelineExecutionStage(job persistence.PipelineQueueRunning) string {
	if job.AttemptedAt == nil || job.OperationState != "" && job.OperationState != "queued" && job.OperationState != "running" {
		return ""
	}
	delivery := provideractivity.JobDelivery(job.JobID, job.Attempt, *job.AttemptedAt)
	return string(provideractivity.CurrentExecution(delivery))
}

// Notify coalesces a change and wakes every connected dashboard stream. It is
// safe to call from any goroutine and never blocks on a slow subscriber.
func (pipeline *OperationsPipeline) Notify() {
	if pipeline == nil {
		return
	}
	pipeline.events.Notify()
}

// Subscribe returns a bounded wake-up channel. It carries no snapshot data, so
// reconnecting clients must re-read the HTTP snapshot.
func (pipeline *OperationsPipeline) Subscribe() (<-chan struct{}, func()) {
	if pipeline == nil {
		return nil, func() {}
	}
	return pipeline.events.Subscribe()
}

type pipelineEvents struct {
	mu       sync.Mutex
	watchers map[chan struct{}]struct{}
	pending  bool
}

func newPipelineEvents() *pipelineEvents {
	return &pipelineEvents{watchers: make(map[chan struct{}]struct{})}
}

func (events *pipelineEvents) Subscribe() (<-chan struct{}, func()) {
	channel := make(chan struct{}, 1)
	events.mu.Lock()
	events.watchers[channel] = struct{}{}
	events.mu.Unlock()
	return channel, func() {
		events.mu.Lock()
		delete(events.watchers, channel)
		close(channel)
		events.mu.Unlock()
	}
}

func (events *pipelineEvents) Notify() {
	events.mu.Lock()
	defer events.mu.Unlock()
	if events.pending || len(events.watchers) == 0 {
		return
	}
	events.pending = true
	time.AfterFunc(pipelineSignalCoalesce, events.flush)
}

func (events *pipelineEvents) flush() {
	events.mu.Lock()
	defer events.mu.Unlock()
	events.pending = false
	for channel := range events.watchers {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
}
