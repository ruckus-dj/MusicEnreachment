package jobs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// IncomingGroupingPool runs one automatic grouping pass at a time. Requests
// made during a pass share its successor: the active pass may already have
// read its input or committed before the new request arrived.
type IncomingGroupingPool struct {
	refresh func(context.Context) error
	wake    chan struct{}
	stopped chan struct{}

	mu              sync.Mutex
	pending         *groupingPass
	running         bool
	dispatchWake    <-chan struct{}
	dispatchRunning bool
	pipelineNotify  func()
}

type groupingPass struct {
	done     chan struct{}
	handoff  bool
	deadline time.Time
	err      error // published by closing done
}

// NewIncomingGroupingPool creates one pool for RunIncomingMatchingHandoff.
func NewIncomingGroupingPool(refresh func(context.Context) error) *IncomingGroupingPool {
	return &IncomingGroupingPool{
		refresh: refresh,
		wake:    make(chan struct{}, 1),
		stopped: make(chan struct{}),
	}
}

// SetPipelineNotifier observes occupancy changes without scheduling work.
func (pool *IncomingGroupingPool) SetPipelineNotifier(notify func()) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.pipelineNotify = notify
}

// PipelinePools reports the two one-slot coordinators in the incoming handoff.
// As on the River side, Ready counts queued work, not the current pass.
func (pool *IncomingGroupingPool) PipelinePools() []service.PipelinePool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	groupingReady := 0
	if pool.pending != nil {
		groupingReady = 1
	}
	return []service.PipelinePool{
		coordinatorPipelinePool("incoming-grouping", pool.running, groupingReady),
		coordinatorPipelinePool("matching-handoff", pool.dispatchRunning, len(pool.dispatchWake)),
	}
}

func coordinatorPipelinePool(kind string, running bool, ready int) service.PipelinePool {
	snapshot := service.PipelinePool{
		Name: kind, Limit: 1, Ready: ready, Running: []service.PipelineRunning{},
	}
	if running {
		snapshot.Busy = 1
		snapshot.Running = append(snapshot.Running, service.PipelineRunning{Kind: kind})
	}
	return snapshot
}

func (pool *IncomingGroupingPool) setDispatchRunning(running bool) {
	pool.mu.Lock()
	pool.dispatchRunning = running
	notify := pool.pipelineNotify
	pool.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// RefreshIfNeeded waits for a new pass without running grouping in the caller's
// worker slot. Canceling a caller doesn't cancel shared work.
func (pool *IncomingGroupingPool) RefreshIfNeeded(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-pool.stopped:
		return context.Canceled
	default:
	}
	deadline, _ := ctx.Deadline()
	pass := pool.enqueue(false, deadline)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-pool.stopped:
		return context.Canceled
	case <-pass.done:
		deliverydiagnostic.ReportGroupingChange(ctx, pass.err)
		return pass.err
	}
}

func (pool *IncomingGroupingPool) request(handoff bool) *groupingPass {
	return pool.enqueue(handoff, time.Time{})
}

func (pool *IncomingGroupingPool) enqueue(handoff bool, deadline time.Time) *groupingPass {
	pool.mu.Lock()
	var notify func()
	if pool.pending == nil {
		pool.pending = &groupingPass{done: make(chan struct{})}
		pool.wake <- struct{}{}
		notify = pool.pipelineNotify
	}
	pool.pending.handoff = pool.pending.handoff || handoff
	pass := pool.pending
	if !deadline.IsZero() && (pass.deadline.IsZero() || deadline.Before(pass.deadline)) {
		pass.deadline = deadline
	}
	pool.mu.Unlock()
	if notify != nil {
		notify()
	}
	return pass
}

func (pool *IncomingGroupingPool) run(ctx context.Context, dispatch chan<- struct{}, logger *slog.Logger) {
	defer close(pool.stopped)
	for {
		select {
		case <-ctx.Done():
			return
		case <-pool.wake:
		}
		pool.mu.Lock()
		pass := pool.pending
		pool.pending = nil
		pool.running = true
		notify := pool.pipelineNotify
		pool.mu.Unlock()
		if notify != nil {
			notify()
		}

		started := time.Now()
		var stats deliverydiagnostic.GroupingPass
		passCtx := deliverydiagnostic.WithGroupingPass(ctx, &stats)
		pass.err = pool.refresh(deliverydiagnostic.WithGroupingDeadline(passCtx, pass.deadline))
		level := slog.LevelInfo
		if pass.err != nil && !errors.Is(pass.err, persistence.ErrIncomingGroupingConflict) {
			level = slog.LevelWarn
		}
		attrs := []slog.Attr{
			slog.String("stage", "matching"), slog.String("reason", maintenanceReason(pass.err)),
			slog.Int64("duration_ms", time.Since(started).Milliseconds()), slog.Bool("handoff", pass.handoff),
			slog.Bool("success", pass.err == nil), slog.Int("computations", stats.Computations),
			slog.Int("cas_attempts", stats.CASAttempts), slog.Int("cas_conflicts", stats.Conflicts),
		}
		if stats.Before != stats.After {
			attrs = append(attrs, slog.Int64("before_revision", stats.Before), slog.Int64("after_revision", stats.After))
			if stats.Comparison != "" {
				attrs = append(attrs, slog.String("grouping_comparison", stats.Comparison))
			}
		}
		logger.LogAttrs(ctx, level, "refresh incoming grouping", attrs...)
		pool.mu.Lock()
		pool.running = false
		notify = pool.pipelineNotify
		pool.mu.Unlock()
		close(pass.done)
		handoff := pass.handoff && ctx.Err() == nil
		if handoff && pass.err == nil {
			signalIncomingMatching(dispatch)
		}
		if notify != nil {
			notify()
		}
		if !handoff || pass.err == nil {
			continue
		}
		pool.request(true)
		waitForMatchingHandoffRetry(ctx)
	}
}
