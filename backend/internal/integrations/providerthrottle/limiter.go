// Package providerthrottle applies shared request pacing and server-directed
// cooldowns to public provider HTTP transports.
//
// A Limiter owns one provider-wide concurrency budget, a minimum delay between
// admitted request starts, an optional delay after the previous response body
// completed, and a cooldown shared by every subsequent request after a provider
// asks the client to slow down. It never retries a request on its own.
package providerthrottle

import (
	"context"
	"io"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

// Options configures a Limiter. Zero values disable the corresponding pacing
// feature except Concurrency, which defaults to one.
type Options struct {
	// Concurrency bounds simultaneous requests. Non-positive values are treated
	// as one.
	Concurrency int

	// StartInterval is the minimum time between successive admitted request
	// starts. A non-positive value disables start pacing.
	StartInterval time.Duration

	// CompletionInterval is the minimum time between the previous response body
	// reaching EOF or being closed and the next request start. A non-positive
	// value disables completion pacing.
	CompletionInterval time.Duration

	// RetryAfterStatuses lists response statuses whose Retry-After header starts
	// a shared cooldown for subsequent requests.
	RetryAfterStatuses []int

	// RetryAfterJitter is the maximum random fraction added to an observed
	// Retry-After delay. For example, 0.3 adds up to thirty percent. Zero
	// disables jitter.
	RetryAfterJitter float64

	// ProgressiveStatus enables exponential cooldown when that status is
	// received without a useful Retry-After header. Zero disables progressive
	// backoff.
	ProgressiveStatus int

	// ProgressiveInitial is the first progressive cooldown. It doubles for each
	// consecutive ProgressiveStatus response. A non-positive value disables
	// progressive backoff.
	ProgressiveInitial time.Duration

	// ProgressiveMax caps the progressive cooldown. A non-positive value uses
	// ProgressiveInitial as the cap.
	ProgressiveMax time.Duration

	// BeforeDispatch revalidates a queued request after both waits, before the
	// HTTP attempt. Setting this hook serializes admission.
	BeforeDispatch func(context.Context) error

	// Now and Random are injectable for deterministic tests.
	Now    func() time.Time
	Random func() float64
}

// Limiter is safe for concurrent use and may wrap multiple base transports. All
// transports it creates share its pacing and cooldown state.
type Limiter struct {
	pool               *providerpool.Pool
	beforeDispatch     func(context.Context) error
	now                func() time.Time
	random             func() float64
	startInterval      time.Duration
	completionInterval time.Duration
	retryAfterStatuses map[int]struct{}
	retryAfterJitter   float64
	progressiveStatus  int
	progressiveInitial time.Duration
	progressiveMax     time.Duration

	mu             sync.Mutex
	lastStart      time.Time
	lastCompleted  time.Time
	cooldownUntil  time.Time
	progressiveRun int
}

// NewLimiter constructs a provider-wide limiter. Request bodies continue to be
// owned by the caller; the limiter only gates request starts and records when a
// response body has completed.
func NewLimiter(options Options) *Limiter {
	if options.Concurrency < 1 || options.BeforeDispatch != nil {
		options.Concurrency = 1
	}
	if options.StartInterval < 0 {
		options.StartInterval = 0
	}
	if options.CompletionInterval < 0 {
		options.CompletionInterval = 0
	}
	if options.RetryAfterJitter < 0 {
		options.RetryAfterJitter = 0
	}
	if options.ProgressiveInitial <= 0 {
		options.ProgressiveStatus = 0
	}
	if options.ProgressiveStatus != 0 && options.ProgressiveMax <= 0 {
		options.ProgressiveMax = options.ProgressiveInitial
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Random == nil {
		options.Random = rand.Float64
	}

	statuses := make(map[int]struct{}, len(options.RetryAfterStatuses))
	for _, status := range options.RetryAfterStatuses {
		statuses[status] = struct{}{}
	}

	return &Limiter{
		pool:               providerpool.New(options.Concurrency, 0),
		beforeDispatch:     options.BeforeDispatch,
		now:                options.Now,
		random:             options.Random,
		startInterval:      options.StartInterval,
		completionInterval: options.CompletionInterval,
		retryAfterStatuses: statuses,
		retryAfterJitter:   options.RetryAfterJitter,
		progressiveStatus:  options.ProgressiveStatus,
		progressiveInitial: options.ProgressiveInitial,
		progressiveMax:     options.ProgressiveMax,
	}
}

// Transport wraps base so admitted requests obey this limiter. The underlying
// concurrency permit is held until the response body reaches EOF or is closed,
// and a nil base uses http.DefaultTransport.
func (l *Limiter) Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if l == nil || l.pool == nil {
		return base
	}
	return l.pool.Transport(&limiterTransport{limiter: l, base: provideractivity.ObserveTransport(base)})
}

type limiterTransport struct {
	limiter *Limiter
	base    http.RoundTripper
}

func (t *limiterTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := t.limiter.wait(request.Context()); err != nil {
		closeRequestBody(request)
		return nil, err
	}
	if check := t.limiter.beforeDispatch; check != nil {
		if err := check(request.Context()); err != nil {
			closeRequestBody(request)
			return nil, err
		}
		// The check may have taken longer than the start interval. The serial
		// permit is still ours, so pace the next request from actual dispatch.
		t.limiter.mu.Lock()
		t.limiter.lastStart = t.limiter.now()
		t.limiter.mu.Unlock()
	}
	response, err := t.base.RoundTrip(request)
	now := t.limiter.now()
	if err != nil {
		t.limiter.complete(now)
		return nil, err
	}
	if response == nil {
		t.limiter.complete(now)
		return nil, nil
	}
	t.limiter.observe(response, now)
	if response.Body == nil {
		t.limiter.complete(now)
		return response, nil
	}
	response.Body = &completionBody{ReadCloser: response.Body, limiter: t.limiter}
	return response, nil
}

func closeRequestBody(request *http.Request) {
	if request.Body != nil {
		_ = request.Body.Close()
	}
}

// wait admits one request at a time. It holds the mutex only while deciding
// whether admission is ready and recording the start, so a canceled wait never
// reserves a future start slot.
func (l *Limiter) wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		l.mu.Lock()
		now := l.now()
		ready := l.readyAtLocked(now)
		if !ready.After(now) {
			l.lastStart = now
			l.mu.Unlock()
			return nil
		}
		delay := ready.Sub(now)
		l.mu.Unlock()

		finishWait := provideractivity.ObserveWait(ctx, provideractivity.StageWaitingRateLimit)
		timer := time.NewTimer(delay)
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

func (l *Limiter) readyAtLocked(now time.Time) time.Time {
	ready := now
	if l.startInterval > 0 {
		if candidate := l.lastStart.Add(l.startInterval); candidate.After(ready) {
			ready = candidate
		}
	}
	if l.completionInterval > 0 {
		if candidate := l.lastCompleted.Add(l.completionInterval); candidate.After(ready) {
			ready = candidate
		}
	}
	if l.cooldownUntil.After(ready) {
		ready = l.cooldownUntil
	}
	return ready
}

func (l *Limiter) complete(now time.Time) {
	l.mu.Lock()
	if now.After(l.lastCompleted) {
		l.lastCompleted = now
	}
	l.mu.Unlock()
}

func (l *Limiter) observe(response *http.Response, now time.Time) {
	status := response.StatusCode

	var progressiveDelay time.Duration
	l.mu.Lock()
	if l.progressiveStatus != 0 && status == l.progressiveStatus {
		l.progressiveRun++
		progressiveDelay = l.progressiveDelayLocked()
	} else if l.progressiveStatus != 0 {
		l.progressiveRun = 0
	}
	_, retryAfterStatus := l.retryAfterStatuses[status]
	l.mu.Unlock()

	delay := progressiveDelay
	if retryAfterStatus {
		if retryDelay, ok := parseRetryAfter(response.Header.Get("Retry-After"), now); ok {
			retryDelay = l.jitter(retryDelay)
			if retryDelay > delay {
				delay = retryDelay
			}
		}
	}
	if delay <= 0 {
		return
	}

	l.mu.Lock()
	if until := now.Add(delay); until.After(l.cooldownUntil) {
		l.cooldownUntil = until
	}
	l.mu.Unlock()
}

func (l *Limiter) progressiveDelayLocked() time.Duration {
	delay := l.progressiveInitial
	for count := 1; count < l.progressiveRun; count++ {
		if delay >= l.progressiveMax {
			return l.progressiveMax
		}
		if delay > time.Duration(math.MaxInt64)/2 {
			return l.progressiveMax
		}
		delay *= 2
	}
	if delay > l.progressiveMax {
		return l.progressiveMax
	}
	return delay
}

func (l *Limiter) jitter(delay time.Duration) time.Duration {
	if delay <= 0 || l.retryAfterJitter <= 0 {
		return delay
	}
	fraction := l.random()
	if fraction < 0 {
		fraction = 0
	} else if fraction > 1 {
		fraction = 1
	}
	return scaleDuration(delay, 1+l.retryAfterJitter*fraction)
}

func scaleDuration(delay time.Duration, factor float64) time.Duration {
	if delay <= 0 || factor <= 1 {
		return delay
	}
	if float64(delay) >= float64(math.MaxInt64)/factor {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(float64(delay) * factor)
}

// parseRetryAfter accepts both delta-seconds and HTTP-date values. Invalid,
// negative, or overflowing delta-seconds are ignored rather than wrapping.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 {
			return 0, false
		}
		const maxSeconds = int64((1<<63 - 1) / int64(time.Second))
		if seconds > maxSeconds {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	if at, err := http.ParseTime(value); err == nil {
		delay := at.Sub(now)
		if delay < 0 {
			delay = 0
		}
		return delay, true
	}
	return 0, false
}

type completionBody struct {
	io.ReadCloser
	limiter *Limiter
	once    sync.Once
}

func (b *completionBody) Read(data []byte) (int, error) {
	count, err := b.ReadCloser.Read(data)
	if err != nil {
		b.complete()
	}
	return count, err
}

func (b *completionBody) Close() error {
	err := b.ReadCloser.Close()
	b.complete()
	return err
}

func (b *completionBody) complete() {
	b.once.Do(func() { b.limiter.complete(b.limiter.now()) })
}
