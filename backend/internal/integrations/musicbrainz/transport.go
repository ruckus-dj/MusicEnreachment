package musicbrainz

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"golang.org/x/time/rate"
)

// ResponseBodyLimit bounds the decompressed response kept for the SDK and raw
// provider projection.
const ResponseBodyLimit = 8 << 20

type requestCollectorKey struct{}
type preWireCheckKey struct{}
type durableLookupRetryKey struct{}

// WithDurableLookupRetries makes River the sole retry owner for an exact
// lookup. Otherwise the SDK can repeat HTTP 429/5xx in a single delivery.
func WithDurableLookupRetries(ctx context.Context) context.Context {
	return context.WithValue(ctx, durableLookupRetryKey{}, true)
}

func durableLookupRetries(ctx context.Context) bool {
	durable, _ := ctx.Value(durableLookupRetryKey{}).(bool)
	return durable
}

var errDurableLookupTransport = errors.New("musicbrainz lookup transport failed")

// LookupCooldownError means the public gate deferred an exact lookup before
// dispatch. A durable worker can schedule the same attempt after Remaining.
type LookupCooldownError struct{ Remaining time.Duration }

func (*LookupCooldownError) Error() string { return "MusicBrainz is in a server-directed cooldown." }

// WithPreWireCheck installs an optional request-specific check. It runs after
// all MusicBrainz permits and throttles, immediately before the HTTP transport.
func WithPreWireCheck(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, preWireCheckKey{}, check)
}

type responseCollector struct {
	directLookup bool
	status       int
	location     string
	requestURL   *url.URL
	mu           sync.Mutex
	responses    [][]byte
	contentTypes []string
	unavailable  *availabilityError
	dispatched   bool
	preWireError error
	wireStarted  time.Time
	wireDuration time.Duration
}

type preWireTransport struct{ base http.RoundTripper }

func (t preWireTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		closeRequestBody(req)
		return nil, err
	}
	if check, ok := ctx.Value(preWireCheckKey{}).(func(context.Context) error); ok && check != nil {
		if err := check(ctx); err != nil {
			if collector, ok := ctx.Value(requestCollectorKey{}).(*responseCollector); ok {
				collector.mu.Lock()
				collector.preWireError = err
				collector.mu.Unlock()
			}
			closeRequestBody(req)
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			closeRequestBody(req)
			return nil, err
		}
	}
	if collector, ok := ctx.Value(requestCollectorKey{}).(*responseCollector); ok {
		collector.mu.Lock()
		collector.dispatched = true
		if collector.directLookup {
			collector.wireStarted = time.Now()
		}
		collector.mu.Unlock()
	}
	return t.base.RoundTrip(req)
}

func isRequestTimeout(ctx context.Context, err error) bool {
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return true
	}
	// The transport may return the context cause itself rather than a net.Error,
	// or report cancellation while unwinding a timed-out request.
	return errors.Is(context.Cause(ctx), errMusicBrainzRequestDeadline) &&
		(errors.Is(err, errMusicBrainzRequestDeadline) || errors.Is(err, context.Canceled))
}

func isTransientHTTPStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (c *responseCollector) observeAvailability(ctx context.Context, status int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dispatched {
		return // Waiting for admission is not a provider outage.
	}
	switch {
	case status == http.StatusTooManyRequests:
		c.unavailable = &availabilityError{reason: "MusicBrainz rate limited the request (HTTP 429)."}
	case isTransientHTTPStatus(status):
		c.unavailable = &availabilityError{reason: fmt.Sprintf("MusicBrainz returned a server error (HTTP %d).", status)}
	case status != 0 && status != http.StatusOK:
		// In particular, do not retry an authoritative error or redirect
		// just because reading its response body timed out.
		c.unavailable = nil
	case isRequestTimeout(ctx, err):
		c.unavailable = &availabilityError{reason: "The MusicBrainz request timed out."}
	case errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH):
		c.unavailable = &availabilityError{reason: "Could not connect to MusicBrainz reliably."}
	default:
		c.unavailable = nil
	}
}

func (c *responseCollector) add(body []byte, contentType string) {
	c.mu.Lock()
	c.responses = append(c.responses, append([]byte(nil), body...))
	c.contentTypes = append(c.contentTypes, contentType)
	c.mu.Unlock()
}

func (c *responseCollector) latestContentType() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.contentTypes) == 0 {
		return ""
	}
	return c.contentTypes[len(c.contentTypes)-1]
}

func (c *responseCollector) last() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.responses) == 0 {
		return nil
	}
	return append([]byte(nil), c.responses[len(c.responses)-1]...)
}

// RequestWaiter is injectable to make limiter behavior deterministic in tests.
type RequestWaiter interface {
	Wait(context.Context) error
}

type rateWaiter struct{ limiter *rate.Limiter }

// Limit exposes the underlying limiter rate so the gate can derive its
// completion spacing from the same budget the waiter enforces.
func (w rateWaiter) Limit() rate.Limit { return w.limiter.Limit() }

func (w rateWaiter) Wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := time.Now()
		reservation := w.limiter.ReserveN(now, 1)
		if !reservation.OK() {
			return errors.New("musicbrainz rate limit reservation failed")
		}
		delay := reservation.DelayFrom(now)
		if delay <= 0 {
			if err := ctx.Err(); err != nil {
				reservation.CancelAt(time.Now())
				return err
			}
			return nil
		}
		// Do not leave a future reservation behind while sleeping. If the
		// timer wakes late, reserve again at the current time so the next
		// admission is still spaced from this one rather than from a stale slot.
		reservation.CancelAt(now)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// PublicRateGate is intended to be shared by every MusicBrainz client. Both
// the SDK and connectivity checks must use this same gate instance.
type PublicRateGate struct {
	waiter        RequestWaiter
	now           func() time.Time
	interval      time.Duration
	bodyPool      *providerpool.Pool
	mu            sync.Mutex
	cooldownUntil time.Time
	lastCompleted time.Time
	serial        chan struct{}
	dispatch      chan struct{}
}

// limitProvider is implemented by waiters backed by a rate.Limiter so the gate
// can derive the completion spacing floor from the configured limit.
type limitProvider interface{ Limit() rate.Limit }

// gateInterval converts a waiter's rate limit into the minimum spacing between
// one dispatch completing and the next being admitted. Waiters that do not
// expose a limit fall back to the public one-request-per-second default.
func gateInterval(waiter RequestWaiter) time.Duration {
	if provider, ok := waiter.(limitProvider); ok {
		if limit := provider.Limit(); limit > 0 {
			return time.Duration(float64(time.Second) / float64(limit))
		}
	}
	return time.Second
}

func NewPublicRateGate() *PublicRateGate {
	return NewPublicRateGateWithWaiter(rateWaiter{rate.NewLimiter(rate.Every(time.Second), 1)}, time.Now)
}

func NewPublicRateGateWithWaiter(waiter RequestWaiter, now func() time.Time) *PublicRateGate {
	if now == nil {
		now = time.Now
	}
	return &PublicRateGate{waiter: waiter, now: now, interval: gateInterval(waiter), bodyPool: providerpool.New(1, 0)}
}

func (g *PublicRateGate) durableLookupCooldown(ctx context.Context) error {
	if !durableLookupRetries(ctx) {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if delay := g.cooldownUntil.Sub(g.now()); delay > 0 {
		return &LookupCooldownError{Remaining: delay}
	}
	return nil
}

func (g *PublicRateGate) wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	if g.serial == nil {
		g.serial = make(chan struct{}, 1)
		g.serial <- struct{}{}
	}
	serial := g.serial
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-serial:
	}
	defer func() { serial <- struct{}{} }()
	for {
		g.mu.Lock()
		now := g.now()
		delay := g.cooldownUntil.Sub(now)
		if delay > 0 && durableLookupRetries(ctx) {
			g.mu.Unlock()
			return &LookupCooldownError{Remaining: delay}
		}
		// Space admission from the previous dispatch's completion as well as
		// from the protocol cooldown. This is a time floor only: it does not
		// consume an extra token, so the waiter budget is not double charged.
		if pace := g.lastCompleted.Add(g.interval).Sub(now); pace > delay {
			delay = pace
		}
		g.mu.Unlock()
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		// Wait only after protocol cooldown so the token bucket is not spent
		// while cooling down. Recheck afterward because another response may
		// extend the server-directed cooldown while this call is queued.
		if g.waiter != nil {
			if err := g.waiter.Wait(ctx); err != nil {
				return err
			}
		}
		g.mu.Lock()
		stillCooling := g.cooldownUntil.After(g.now())
		g.mu.Unlock()
		if !stillCooling {
			return nil
		}
	}
}

// dispatchRoundTrip serializes the entire public round trip behind the gate's
// dispatch permit. Holding the permit across the underlying RoundTrip (not only
// across admission) prevents a descheduled caller from being overtaken by a
// later request, which would otherwise dispatch out of order. The permit is
// released only after fn returns and the completion time is recorded, so the
// next dispatch is spaced from this completion by at least g.interval. The
// dispatch permit is a separate channel from wait's admission permit, so
// waiting here never reenters wait and cannot deadlock.
func (g *PublicRateGate) dispatchRoundTrip(ctx context.Context, fn func() (*http.Response, error)) (*http.Response, error) {
	if g == nil {
		return fn()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := g.durableLookupCooldown(ctx); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.dispatch == nil {
		g.dispatch = make(chan struct{}, 1)
		g.dispatch <- struct{}{}
	}
	dispatch := g.dispatch
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-dispatch:
	}
	defer func() { dispatch <- struct{}{} }()
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	resp, err := fn()
	g.mu.Lock()
	g.lastCompleted = g.now()
	g.mu.Unlock()
	return resp, err
}

func (g *PublicRateGate) observeRetryAfter(value string, now time.Time) {
	if g == nil {
		return
	}
	value = strings.TrimSpace(value)
	var until time.Time
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 {
		const maxSeconds = int64((1<<63 - 1) / int64(time.Second))
		if seconds > maxSeconds {
			until = now.Add(time.Duration(1<<63 - 1))
		} else {
			until = now.Add(time.Duration(seconds) * time.Second)
		}
	} else if date, err := http.ParseTime(value); err == nil && date.After(now) {
		until = date
	}
	if until.IsZero() {
		return
	}
	g.mu.Lock()
	if until.After(g.cooldownUntil) {
		g.cooldownUntil = until
	}
	g.mu.Unlock()
}

type governedTransport struct {
	base             http.RoundTripper
	gate             *PublicRateGate
	selfHosted       *selfHostedGate
	sharedSelfHosted *SelfHostedRateGate
	selfHostedPool   *providerpool.Pool
}

func (t *governedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	base = preWireTransport{base: provideractivity.ObserveTransport(base)}
	public := IsPublicHost(req.URL.Hostname())
	requestTransport := base
	if !public {
		if t.selfHosted != nil || t.sharedSelfHosted != nil {
			requestTransport = selfHostedThrottleTransport{base: base, selfHosted: t.selfHosted, shared: t.sharedSelfHosted}
		}
		if t.selfHostedPool != nil {
			// Acquire the shared concurrency permit before spending the optional
			// throttle budget so queued requests cannot pass the throttle while
			// the pool is full and then burst when capacity frees.
			requestTransport = t.selfHostedPool.Transport(requestTransport)
		}
	} else if t.gate != nil && t.gate.bodyPool != nil {
		requestTransport = t.gate.bodyPool.Transport(base)
	}
	dispatched := false
	roundTrip := func() (*http.Response, error) {
		dispatched = true
		response, roundTripErr := requestTransport.RoundTrip(req)
		if collector, ok := req.Context().Value(requestCollectorKey{}).(*responseCollector); ok {
			status := 0
			if response != nil {
				status = response.StatusCode
			}
			collector.mu.Lock()
			preWireError := collector.preWireError
			collector.mu.Unlock()
			if preWireError == nil {
				collector.observeAvailability(req.Context(), status, roundTripErr)
			}
		}
		if roundTripErr != nil {
			return nil, roundTripErr
		}
		if public && t.gate != nil && (response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusServiceUnavailable) {
			// Observe the server-directed cooldown before the dispatch permit is
			// released so the next dispatch is admitted against it.
			t.gate.observeRetryAfter(response.Header.Get("Retry-After"), t.gate.now())
		}
		return response, nil
	}
	var resp *http.Response
	var err error
	if public && t.gate != nil {
		resp, err = t.gate.dispatchRoundTrip(req.Context(), roundTrip)
	} else {
		resp, err = roundTrip()
	}
	collector, _ := req.Context().Value(requestCollectorKey{}).(*responseCollector)
	durable := collector != nil && collector.directLookup && durableLookupRetries(req.Context())
	if err != nil {
		if !dispatched {
			closeRequestBody(req)
		}
		if durable {
			if public && t.gate != nil && !dispatched {
				// A cooldown may have started while this lookup waited for
				// the dispatch permit. Prefer deferral over a queue timeout.
				if cooldown := t.gate.durableLookupCooldown(req.Context()); cooldown != nil {
					err = cooldown
				}
			}
			var cooldown *LookupCooldownError
			if errors.As(err, &cooldown) {
				collector.mu.Lock()
				collector.preWireError = cooldown
				collector.mu.Unlock()
			}
			// The collector retains safe availability and pre-wire outcomes.
			// Do not give the SDK raw network errors to log.
			return nil, errDurableLookupTransport
		}
		return nil, err
	}
	if collector != nil && resp.Body != nil {
		if durable &&
			(resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599)) {
			// Keep all 5xx responses out of the SDK's status retry loop,
			// but only let the durable worker retry known transient statuses.
			_ = resp.Body.Close()
			if isTransientHTTPStatus(resp.StatusCode) {
				return nil, ErrTemporarilyUnavailable
			}
			return nil, errDurableLookupTransport
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, ResponseBodyLimit+1))
		if collector.directLookup {
			collector.mu.Lock()
			collector.wireDuration = time.Since(collector.wireStarted)
			duration := collector.wireDuration
			collector.mu.Unlock()
			slog.DebugContext(req.Context(), "musicbrainz direct lookup HTTP exchange completed",
				"status", resp.StatusCode, "wire_duration_us", duration.Microseconds(), "body_read_ok", readErr == nil)
		}
		closeErr := resp.Body.Close()
		if readErr != nil {
			collector.observeAvailability(req.Context(), resp.StatusCode, readErr)
			if durable {
				return nil, errDurableLookupTransport
			}
			return nil, fmt.Errorf("read musicbrainz response: %w", readErr)
		}
		collector.add(body, resp.Header.Get("Content-Type"))
		collector.mu.Lock()
		collector.status = resp.StatusCode
		collector.location = ""
		if locations := resp.Header.Values("Location"); len(locations) == 1 {
			collector.location = locations[0]
		}
		urlCopy := *req.URL
		collector.requestURL = &urlCopy
		collector.mu.Unlock()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if closeErr != nil {
			if durable {
				return nil, errDurableLookupTransport
			}
			return nil, fmt.Errorf("close musicbrainz response: %w", closeErr)
		}
	}
	return resp, nil
}

func closeRequestBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

// selfHostedThrottleTransport applies the optional self-hosted delay after the
// shared pool has admitted the request, so throttle waits never outnumber the
// pool's available capacity.
type selfHostedThrottleTransport struct {
	base       http.RoundTripper
	selfHosted *selfHostedGate
	shared     *SelfHostedRateGate
}

func (t selfHostedThrottleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.selfHosted != nil {
		if err := t.selfHosted.wait(req.Context()); err != nil {
			closeRequestBody(req)
			return nil, err
		}
	}
	if t.shared != nil {
		if err := t.shared.Wait(req.Context()); err != nil {
			closeRequestBody(req)
			return nil, err
		}
	}
	return t.base.RoundTrip(req)
}

// IsPublicHost reports whether host belongs to the public MusicBrainz service.
// Self-hosted addresses must never consume the public request budget.
func IsPublicHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "musicbrainz.org" || strings.HasSuffix(host, ".musicbrainz.org")
}

type selfHostedGate struct {
	limiter *rate.Limiter
}

// SelfHostedRateGate retains one request budget while its configured interval
// changes. Applications share it across providers built from runtime settings.
type SelfHostedRateGate struct {
	mu           sync.Mutex
	interval     time.Duration
	lastDispatch time.Time
	serial       chan struct{}
}

func (g *SelfHostedRateGate) Configure(delaySeconds float64) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.interval = time.Duration(delaySeconds * float64(time.Second))
	g.mu.Unlock()
}

func (g *SelfHostedRateGate) Wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	if g.serial == nil {
		g.serial = make(chan struct{}, 1)
		g.serial <- struct{}{}
	}
	serial := g.serial
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-serial:
	}
	defer func() { serial <- struct{}{} }()
	g.mu.Lock()
	interval := g.interval
	lastDispatch := g.lastDispatch
	g.mu.Unlock()
	if interval <= 0 {
		return ctx.Err()
	}
	delay := time.Until(lastDispatch.Add(interval))
	if delay <= 0 {
		g.mu.Lock()
		g.lastDispatch = time.Now()
		g.mu.Unlock()
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		if err := ctx.Err(); err != nil {
			return err
		}
		g.mu.Lock()
		g.lastDispatch = time.Now()
		g.mu.Unlock()
		return nil
	}
}

func (g *selfHostedGate) wait(ctx context.Context) error {
	if g == nil || g.limiter == nil {
		return nil
	}
	return g.limiter.Wait(ctx)
}

// NewGovernedHTTPClient constructs the shared HTTP transport used by the
// existing connectivity checker and all SDK adapters.
func NewGovernedHTTPClient(gate *PublicRateGate) *http.Client {
	return newGovernedHTTPClient(gate, nil)
}

// NewGovernedHTTPClientWithSelfHostedPool constructs the shared public
// transport while also applying pool admission to non-public request hosts.
// Public MusicBrainz hosts keep using gate exclusively, so the self-hosted
// pool never consumes the public budget.
func NewGovernedHTTPClientWithSelfHostedPool(gate *PublicRateGate, pool *providerpool.Pool) *http.Client {
	return newGovernedHTTPClient(gate, pool)
}

func newGovernedHTTPClient(gate *PublicRateGate, pool *providerpool.Pool) *http.Client {
	return &http.Client{
		Transport: &governedTransport{base: http.DefaultTransport, gate: gate, selfHostedPool: pool},
		Timeout:   RequestTimeout,
	}
}
