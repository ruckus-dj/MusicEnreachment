// Package providerpool bounds process-shared provider HTTP concurrency and,
// optionally, the spacing between request starts.
package providerpool

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/capacity"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

// Pool is safe for concurrent use. It is shared by every transport it creates,
// so the concurrency and spacing budgets apply across all provider clients.
type Pool struct {
	slots    *capacity.Limiter
	interval time.Duration

	mu        sync.Mutex
	lastStart time.Time
	now       func() time.Time

	usageMu  sync.Mutex
	busy     int
	waiting  int
	observer func()
}

// New constructs a pool admitting at most concurrency requests at a time.
// Non-positive concurrency is treated as one so the pool cannot deadlock. When
// interval is positive, request starts are spaced by at least that duration;
// a non-positive interval disables spacing entirely.
func New(concurrency int, interval time.Duration) *Pool {
	if interval < 0 {
		interval = 0
	}
	return &Pool{
		slots:    capacity.New(concurrency),
		interval: interval,
		now:      time.Now,
	}
}

// SetLimit changes admission without stopping existing HTTP responses.
func (p *Pool) SetLimit(limit int) {
	p.usageMu.Lock()
	p.slots.SetLimit(limit)
	p.usageMu.Unlock()
	p.notifyChange()
}

// Usage returns a consistent snapshot of held permits, the limit, and waiters.
func (p *Pool) Usage() (busy, limit, waiting int) {
	if p == nil {
		return 0, 0, 0
	}
	p.usageMu.Lock()
	defer p.usageMu.Unlock()
	return p.busy, p.slots.Limit(), p.waiting
}

// SetChangeObserver installs an optional wake-up callback for usage changes.
// Callbacks may run concurrently and must not block.
func (p *Pool) SetChangeObserver(observer func()) {
	p.usageMu.Lock()
	p.observer = observer
	p.usageMu.Unlock()
}

func (p *Pool) notifyChange() {
	p.usageMu.Lock()
	observer := p.observer
	p.usageMu.Unlock()
	if observer != nil {
		observer()
	}
}

// Transport wraps base so each request holds a pool permit until its response
// body reaches EOF or is closed. A nil base uses http.DefaultTransport.
func (p *Pool) Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if p == nil {
		return base
	}
	return &transport{pool: p, base: base}
}

type transport struct {
	pool *Pool
	base http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	release, err := t.pool.acquire(req.Context())
	if err != nil {
		closeRequestBody(req)
		return nil, err
	}
	response, err := t.base.RoundTrip(req)
	if err != nil {
		release()
		return nil, err
	}
	if response == nil || response.Body == nil {
		release()
		return response, nil
	}
	response.Body = &permitBody{ReadCloser: response.Body, release: release}
	return response, nil
}

func closeRequestBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

func (p *Pool) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var finishWait func(error)
	release, err := p.slots.AcquireObserved(ctx, func() {
		finishWait = provideractivity.ObserveWait(ctx, provideractivity.StageWaitingHTTPSlot)
		p.usageMu.Lock()
		p.waiting++
		p.usageMu.Unlock()
		p.notifyChange()
	})
	if finishWait != nil {
		finishWait(err)
	}

	p.usageMu.Lock()
	if finishWait != nil {
		p.waiting--
	}
	if err == nil {
		p.busy++
	}
	p.usageMu.Unlock()
	p.notifyChange()
	if err != nil {
		return nil, err
	}
	var once sync.Once
	releaseSlot := release
	release = func() {
		changed := false
		once.Do(func() {
			p.usageMu.Lock()
			p.busy--
			p.usageMu.Unlock()
			releaseSlot()
			changed = true
		})
		if changed {
			p.notifyChange()
		}
	}
	if err := p.waitStart(ctx); err != nil {
		release()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// waitStart serializes admissions and advances the next start slot only when a
// request is actually admitted. A canceled wait therefore leaves no artificial
// gap for the next request.
func (p *Pool) waitStart(ctx context.Context) error {
	if p.interval <= 0 {
		return nil
	}
	for {
		p.mu.Lock()
		now := p.now()
		wait := p.lastStart.Add(p.interval).Sub(now)
		if wait <= 0 {
			if err := ctx.Err(); err != nil {
				p.mu.Unlock()
				return err
			}
			p.lastStart = now
			p.mu.Unlock()
			return nil
		}
		p.mu.Unlock()
		finishWait := provideractivity.ObserveWait(ctx, provideractivity.StageWaitingRateLimit)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			finishWait(ctx.Err())
			return ctx.Err()
		case <-timer.C:
			finishWait(nil)
		}
	}
}

type permitBody struct {
	io.ReadCloser
	release func()
}

func (b *permitBody) Read(data []byte) (int, error) {
	count, err := b.ReadCloser.Read(data)
	if err != nil {
		b.release()
	}
	return count, err
}

func (b *permitBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}
