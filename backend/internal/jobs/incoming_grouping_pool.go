package jobs

import (
	"context"
	"log/slog"
	"sync"
)

// IncomingGroupingPool runs one automatic grouping pass at a time. Requests
// made during a pass share its successor: the active pass may already have
// read its input or committed before the new request arrived.
type IncomingGroupingPool struct {
	refresh func(context.Context) error
	wake    chan struct{}
	stopped chan struct{}

	mu      sync.Mutex
	pending *groupingPass
}

type groupingPass struct {
	done    chan struct{}
	handoff bool
	err     error // published by closing done
}

// NewIncomingGroupingPool creates one pool for RunIncomingMatchingHandoff.
func NewIncomingGroupingPool(refresh func(context.Context) error) *IncomingGroupingPool {
	return &IncomingGroupingPool{
		refresh: refresh,
		wake:    make(chan struct{}, 1),
		stopped: make(chan struct{}),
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
	pass := pool.request(false)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-pool.stopped:
		return context.Canceled
	case <-pass.done:
		return pass.err
	}
}

func (pool *IncomingGroupingPool) request(handoff bool) *groupingPass {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.pending == nil {
		pool.pending = &groupingPass{done: make(chan struct{})}
		pool.wake <- struct{}{}
	}
	pool.pending.handoff = pool.pending.handoff || handoff
	return pool.pending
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
		pool.mu.Unlock()

		pass.err = pool.refresh(ctx)
		close(pass.done)
		if !pass.handoff || ctx.Err() != nil {
			continue
		}
		if pass.err == nil {
			signalIncomingMatching(dispatch)
			continue
		}
		logger.WarnContext(ctx, "refresh incoming grouping", "error", pass.err)
		pool.request(true)
		waitForMatchingHandoffRetry(ctx)
	}
}
