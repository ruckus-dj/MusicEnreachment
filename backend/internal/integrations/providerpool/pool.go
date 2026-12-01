// Package providerpool bounds process-shared provider HTTP concurrency and,
// optionally, the spacing between request starts.
package providerpool

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

// Pool is safe for concurrent use. It is shared by every transport it creates,
// so the concurrency and spacing budgets apply across all provider clients.
type Pool struct {
	tokens   chan struct{}
	interval time.Duration

	mu        sync.Mutex
	lastStart time.Time
	now       func() time.Time
}

// New constructs a pool admitting at most concurrency requests at a time.
// Non-positive concurrency is treated as one so the pool cannot deadlock. When
// interval is positive, request starts are spaced by at least that duration;
// a non-positive interval disables spacing entirely.
func New(concurrency int, interval time.Duration) *Pool {
	if concurrency < 1 {
		concurrency = 1
	}
	if interval < 0 {
		interval = 0
	}
	pool := &Pool{
		tokens:   make(chan struct{}, concurrency),
		interval: interval,
		now:      time.Now,
	}
	for range concurrency {
		pool.tokens <- struct{}{}
	}
	return pool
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
	permit, err := t.pool.acquire(req.Context())
	if err != nil {
		closeRequestBody(req)
		return nil, err
	}
	response, err := t.base.RoundTrip(req)
	if err != nil {
		permit.release()
		return nil, err
	}
	if response == nil || response.Body == nil {
		permit.release()
		return response, nil
	}
	response.Body = &permitBody{ReadCloser: response.Body, release: permit.release}
	return response, nil
}

func closeRequestBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

func (p *Pool) acquire(ctx context.Context) (*permit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.tokens:
	}
	if err := p.waitStart(ctx); err != nil {
		p.tokens <- struct{}{}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		p.tokens <- struct{}{}
		return nil, err
	}
	return &permit{pool: p}, nil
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
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

type permit struct {
	pool *Pool
	once sync.Once
}

func (p *permit) release() {
	p.once.Do(func() { p.pool.tokens <- struct{}{} })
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
