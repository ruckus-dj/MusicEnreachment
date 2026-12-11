// Package capacity provides a resizable admission limiter for process-wide
// resources such as heavy subprocesses or provider requests.
package capacity

import (
	"context"
	"sync"
)

// Limiter admits at most its current limit of concurrent callers. The limit can
// be changed at runtime. Lowering it never revokes an admission already granted;
// new admissions wait until the number in use falls below the new limit.
//
// Waiters are admitted in arrival order. A zero value is not valid; use New.
type Limiter struct {
	mu      sync.Mutex
	limit   int
	inUse   int
	waiters []*waiter
}

type waiter struct {
	ready chan struct{}
}

// New constructs a limiter admitting at most limit callers at a time. A limit
// below one is treated as one so the limiter cannot deadlock permanently.
func New(limit int) *Limiter {
	if limit < 1 {
		limit = 1
	}
	return &Limiter{limit: limit}
}

// Acquire admits one caller and returns an idempotent release function. It
// blocks until a slot is available, the context is canceled, or the deadline
// passes. A successful caller must call release exactly once when it no longer
// holds the slot; repeated calls to release are harmless.
//
// A nil limiter admits without bound, which keeps an omitted dependency usable
// in tests. Production callers should always supply a limiter.
func (l *Limiter) Acquire(ctx context.Context) (func(), error) {
	return l.AcquireObserved(ctx, nil)
}

// AcquireObserved calls queued only when admission had to join the wait list.
func (l *Limiter) AcquireObserved(ctx context.Context, queued func()) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	l.mu.Lock()
	if l.inUse < l.limit && len(l.waiters) == 0 {
		l.inUse++
		l.mu.Unlock()
		return l.releaseFunc(), nil
	}
	pending := &waiter{ready: make(chan struct{})}
	l.waiters = append(l.waiters, pending)
	l.mu.Unlock()
	if queued != nil {
		queued()
	}

	select {
	case <-pending.ready:
		if err := ctx.Err(); err != nil {
			l.release()
			return nil, err
		}
		return l.releaseFunc(), nil
	case <-ctx.Done():
		l.mu.Lock()
		if l.removeLocked(pending) {
			// Removing the waiter may leave room for a successor when the
			// canceled waiter was ahead of it.
			l.dispatchLocked()
			l.mu.Unlock()
			return nil, ctx.Err()
		}
		// The waiter was admitted concurrently with cancellation. Honor the
		// admission, then return the slot before reporting the cancellation.
		l.mu.Unlock()
		<-pending.ready
		l.release()
		return nil, ctx.Err()
	}
}

// SetLimit changes the maximum number of concurrent admissions. A limit below
// one is treated as one. Raising the limit admits queued callers immediately;
// lowering it lets existing admissions finish without granting new slots until
// the number in use is below the new limit.
func (l *Limiter) SetLimit(limit int) {
	if l == nil {
		return
	}
	if limit < 1 {
		limit = 1
	}
	l.mu.Lock()
	l.limit = limit
	l.dispatchLocked()
	l.mu.Unlock()
}

// Limit returns the current maximum number of concurrent admissions.
func (l *Limiter) Limit() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

// InUse returns the number of admissions currently held.
func (l *Limiter) InUse() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inUse
}

// Waiting returns the number of callers queued for an admission.
func (l *Limiter) Waiting() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.waiters)
}

func (l *Limiter) releaseFunc() func() {
	var once sync.Once
	return func() {
		once.Do(l.release)
	}
}

func (l *Limiter) release() {
	l.mu.Lock()
	if l.inUse > 0 {
		l.inUse--
	}
	l.dispatchLocked()
	l.mu.Unlock()
}

func (l *Limiter) dispatchLocked() {
	for len(l.waiters) > 0 && l.inUse < l.limit {
		next := l.waiters[0]
		l.waiters[0] = nil
		l.waiters = l.waiters[1:]
		l.inUse++
		close(next.ready)
	}
	if len(l.waiters) == 0 {
		l.waiters = nil
	}
}

func (l *Limiter) removeLocked(target *waiter) bool {
	for index, candidate := range l.waiters {
		if candidate != target {
			continue
		}
		copy(l.waiters[index:], l.waiters[index+1:])
		l.waiters[len(l.waiters)-1] = nil
		l.waiters = l.waiters[:len(l.waiters)-1]
		if len(l.waiters) == 0 {
			l.waiters = nil
		}
		return true
	}
	return false
}
