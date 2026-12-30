package musicbrainz

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

// ResponseBodyLimit bounds the decompressed response kept for provider projection.
const ResponseBodyLimit = 8 << 20

// Keep the admission budget independent of the wire deadline. Both are still
// bounded by their caller, including a durable lookup's outer retry window.
const providerAdmissionTimeout = 60 * time.Second

var (
	errMusicBrainzAdmissionDeadline = errors.New("musicbrainz admission deadline")
	errMusicBrainzRequestDeadline   = errors.New("musicbrainz request deadline")
)

type requestCollectorKey struct{}
type preWireCheckKey struct{}
type backgroundCheckKey struct{}
type durableLookupRetryKey struct{}
type recordingProbeKey struct{}
type mandatoryArtistSearchDispatchKey struct{}

// WithMandatoryArtistSearchDispatch limits SearchArtists to at most one HTTP
// dispatch, without following redirects. For custom RoundTrippers the adapter
// guarantees one invocation; it cannot control retries inside the transport.
func WithMandatoryArtistSearchDispatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, mandatoryArtistSearchDispatchKey{}, true)
}

func mandatoryArtistSearchDispatch(ctx context.Context) bool {
	collector, _ := ctx.Value(requestCollectorKey{}).(*responseCollector)
	return collector != nil && collector.mandatoryArtistSearch
}

// WithRecordingProbe uses the governed single-dispatch path for the one
// direct request allowed after a failed recording browse.
func WithRecordingProbe(ctx context.Context) context.Context {
	return context.WithValue(WithDurableLookupRetries(ctx), recordingProbeKey{}, true)
}

// WithDurableLookupRetries enables cooldown deferral and exchange diagnostics
// for an exact lookup. Only WithDelivery enables scheduled retries.
func WithDurableLookupRetries(ctx context.Context) context.Context {
	return context.WithValue(ctx, durableLookupRetryKey{}, true)
}

func durableLookupRetries(ctx context.Context) bool {
	durable, _ := ctx.Value(durableLookupRetryKey{}).(bool)
	_, scheduled := ctx.Value(deliveryKey{}).(*deliveryState)
	return durable || scheduled
}

// LookupCooldownError means the server deferred admission before dispatch.
// A durable request can be scheduled without consuming a network attempt.
type LookupCooldownError struct{ Remaining time.Duration }

func (*LookupCooldownError) Error() string { return "MusicBrainz is in a server-directed cooldown." }

// WithPreWireCheck installs an optional request-specific check. It runs after
// all MusicBrainz permits and throttles, immediately before the HTTP transport.
func WithPreWireCheck(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, preWireCheckKey{}, check)
}

// WithBackgroundCheck keeps the scheduling check independent of per-request
// reservations. Replacing a reservation on retry cannot stack callbacks.
func WithBackgroundCheck(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, backgroundCheckKey{}, check)
}

type responseCollector struct {
	delivery      *deliveryRequest
	kind          requestKind
	directLookup  bool
	status        int
	location      string
	requestURL    *url.URL
	mu            sync.Mutex
	body          []byte
	contentType   string
	unavailable   *availabilityError
	dispatched    bool
	preWireError  error
	lastStatus    int
	networkFailed bool
	wireDuration  time.Duration
	wireMeasured  bool

	mandatoryArtistSearch bool
	retryAfter            time.Time
	serverSHA256          [32]byte
	networkCause          error
}

type preWireTransport struct {
	base         http.RoundTripper
	checkCatalog func(context.Context) error
	checkServer  func(context.Context) error
	wireContext  func() context.Context
}

func (t preWireTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		closeRequestBody(req)
		return nil, err
	}
	// Do not reserve a request-specific attempt for a disabled catalog.
	requestCheck, _ := ctx.Value(preWireCheckKey{}).(func(context.Context) error)
	background, _ := ctx.Value(backgroundCheckKey{}).(func(context.Context) error)
	checks := []func(context.Context) error{t.checkCatalog, t.checkServer}
	if background != nil || requestCheck != nil {
		// A reservation can wait on locks while the catalog is disabled.
		checks = append(checks, background, requestCheck, t.checkCatalog)
	}
	if t.checkServer != nil && (background != nil || requestCheck != nil) {
		checks = append(checks, t.checkServer)
	}
	for _, check := range checks {
		if check == nil {
			continue
		}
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
		if collector.delivery != nil {
			if err := collector.delivery.reserve(ctx); err != nil {
				collector.mu.Lock()
				collector.preWireError = err
				collector.mu.Unlock()
				closeRequestBody(req)
				return nil, err
			}
		}
		collector.mu.Lock()
		collector.dispatched = true
		collector.mu.Unlock()
	}
	if t.wireContext != nil {
		req = req.WithContext(t.wireContext())
	}
	return t.base.RoundTrip(req)
}

func directLookupLogAttrs(ctx context.Context) []any {
	attributes := []any{"stage", string(provideractivity.StageProcessingResponse)}
	if delivery, ok := provideractivity.DeliveryFromContext(ctx); ok {
		attributes = append(attributes, "operation_id", delivery.OperationID, "job_id", delivery.RiverJobID,
			"attempt", delivery.Attempt, "execution_epoch", delivery.ExecutionEpoch)
	}
	return attributes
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

func (c *responseCollector) observeAvailability(ctx context.Context, response *http.Response, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dispatched {
		return // Waiting for admission is not a provider outage.
	}
	status := 0
	if response != nil {
		status = response.StatusCode
	}
	c.lastStatus = status
	c.networkFailed = err != nil
	var dns *net.DNSError
	scopedDNS := false
	if c.mandatoryArtistSearch {
		c.networkCause = err
	}
	if c.mandatoryArtistSearch || c.delivery != nil {
		scopedDNS = errors.As(err, &dns)
	}
	switch {
	case status == http.StatusTooManyRequests:
		c.unavailable = &availabilityError{code: "http_status", status: status, reason: "MusicBrainz rate limited the request (HTTP 429)."}
	case isTransientHTTPStatus(status):
		c.unavailable = &availabilityError{code: "http_status", status: status, reason: fmt.Sprintf("MusicBrainz returned a server error (HTTP %d).", status)}
	case status != 0 && status != http.StatusOK:
		// In particular, do not retry an authoritative error or redirect
		// just because reading its response body timed out.
		c.unavailable = nil
	case (c.mandatoryArtistSearch || c.delivery != nil) && errors.Is(err, context.Canceled) &&
		!errors.Is(context.Cause(ctx), errMusicBrainzRequestDeadline):
		c.unavailable = nil
	case scopedDNS && dns.IsNotFound:
		c.unavailable = nil
	case isRequestTimeout(ctx, err):
		c.unavailable = &availabilityError{code: "http_deadline", reason: "The MusicBrainz request timed out."}
	case scopedDNS && !dns.IsTemporary:
		// A permanent resolver failure isn't made retryable by a nested errno.
		c.unavailable = nil
	case scopedDNS || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) ||
		((c.mandatoryArtistSearch || c.delivery != nil) && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF))):
		c.unavailable = &availabilityError{code: "network_failure", reason: "Could not connect to MusicBrainz reliably."}
	default:
		c.unavailable = nil
	}
	if c.unavailable != nil && response == nil && err != nil {
		cancelled := errors.Is(err, context.Canceled) && !errors.Is(context.Cause(ctx), errMusicBrainzRequestDeadline)
		c.unavailable.retryable = !cancelled && (!errors.As(err, &dns) || !dns.IsNotFound && (dns.IsTemporary || dns.Timeout()))
	}
}

func (c *responseCollector) add(body []byte, contentType string) {
	c.mu.Lock()
	c.body = body
	c.contentType = contentType
	c.mu.Unlock()
}

func (c *responseCollector) latestContentType() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.contentType
}

func (c *responseCollector) last() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body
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
		if err := waitMusicBrainzRateInterval(ctx, delay); err != nil {
			return err
		}
	}
}

func waitMusicBrainzRateInterval(ctx context.Context, delay time.Duration) error {
	finishWait := provideractivity.ObserveWait(ctx, provideractivity.StageWaitingRateLimit)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		finishWait(ctx.Err())
		return ctx.Err()
	case <-timer.C:
		finishWait(ctx.Err())
		return ctx.Err()
	}
}

// PublicRateGate is intended to be shared by the provider and connectivity checks.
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

func (g *PublicRateGate) cooldownDeferral(ctx context.Context) error {
	if !mandatoryArtistSearchDispatch(ctx) && !durableLookupRetries(ctx) {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cooldownDeferralLocked(ctx, g.cooldownUntil.Sub(g.now()))
}

func (g *PublicRateGate) cooldownDeferralLocked(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	if mandatoryArtistSearchDispatch(ctx) {
		return &mandatoryArtistSearchRetryAfterError{
			err:   &LookupCooldownError{Remaining: delay},
			until: g.cooldownUntil,
		}
	}
	if durableLookupRetries(ctx) {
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
		if err := g.cooldownDeferralLocked(ctx, delay); err != nil {
			g.mu.Unlock()
			return err
		}
		// Space admission from the previous dispatch's completion as well as
		// from the protocol cooldown. This is a time floor only: it does not
		// consume an extra token, so the waiter budget is not double charged.
		if pace := g.lastCompleted.Add(g.interval).Sub(now); pace > delay {
			delay = pace
		}
		g.mu.Unlock()
		if delay > 0 {
			if err := waitMusicBrainzRateInterval(ctx, delay); err != nil {
				return err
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
func (g *PublicRateGate) dispatchRoundTrip(ctx context.Context, exchange *httpExchange, fn func() (*http.Response, error)) (*http.Response, error) {
	if g == nil {
		return fn()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := g.cooldownDeferral(ctx); err != nil {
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
	case <-dispatch:
	default:
		started := time.Now()
		finishWait := provideractivity.ObserveWait(ctx, provideractivity.StageWaitingHTTPSlot)
		select {
		case <-ctx.Done():
			exchange.dispatch.add(time.Since(started))
			finishWait(ctx.Err())
			return nil, ctx.Err()
		case <-dispatch:
			exchange.dispatch.add(time.Since(started))
			finishWait(nil)
		}
	}
	defer func() { dispatch <- struct{}{} }()
	if err := exchange.admitRate(ctx, g.wait); err != nil {
		return nil, err
	}
	resp, err := fn()
	g.mu.Lock()
	g.lastCompleted = g.now()
	g.mu.Unlock()
	return resp, err
}

func parseRetryAfter(value string, now time.Time, legacy bool) time.Time {
	value = strings.TrimSpace(value)
	// Older calls keep the public gate's historical acceptance of "+N".
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil &&
		((legacy && seconds > 0) || (value[0] >= '0' && value[0] <= '9')) {
		const maxSeconds = int64((1<<63 - 1) / int64(time.Second))
		if seconds > maxSeconds {
			return now.Add(time.Duration(1<<63 - 1))
		}
		return now.Add(time.Duration(seconds) * time.Second)
	}
	date, _ := http.ParseTime(value)
	return date
}

func (g *PublicRateGate) observeRetryAfter(until, now time.Time) {
	if !until.After(now) {
		return
	}
	g.mu.Lock()
	if until.After(g.cooldownUntil) {
		g.cooldownUntil = until
	}
	g.mu.Unlock()
}

type governedTransport struct {
	servers          *serverCooldowns
	base             http.RoundTripper
	gate             *PublicRateGate
	selfHosted       *selfHostedGate
	sharedSelfHosted *SelfHostedRateGate
	checkCatalog     func(context.Context) error
	selfHostedPool   *providerpool.Pool
}

type backgroundDeliveryKey struct{}

// WithBackgroundDelivery applies to every worker queue, including jobs that
// may read the catalog cache but have no authority to dispatch a request.
func WithBackgroundDelivery(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundDeliveryKey{}, true)
}

var errMissingDelivery = errors.New("background MusicBrainz request requires a delivery journal")

func (t *governedTransport) RoundTrip(req *http.Request) (result *http.Response, resultErr error) {
	parent := req.Context()
	collector, _ := parent.Value(requestCollectorKey{}).(*responseCollector)
	if parent.Value(backgroundDeliveryKey{}) != nil && (collector == nil || collector.delivery == nil) {
		closeRequestBody(req)
		if collector != nil {
			collector.mu.Lock()
			collector.preWireError = errMissingDelivery
			collector.mu.Unlock()
		}
		return nil, errMissingDelivery
	}
	probe, _ := parent.Value(probeExchangeKey{}).(*probeExchange)
	exchange := &httpExchange{id: nextExchangeID.Add(1), started: time.Now()}
	mandatory := collector != nil && collector.mandatoryArtistSearch
	durable := collector != nil && (collector.delivery != nil || collector.directLookup && durableLookupRetries(parent))
	if collector != nil {
		exchange.kind = collector.kind
	} else if probe != nil {
		exchange.kind = requestConnectivity
	}
	wireCtx := parent
	startWire := func() context.Context { return wireCtx }
	if collector != nil {
		admissionCtx, cancelAdmission := context.WithTimeoutCause(parent, providerAdmissionTimeout, errMusicBrainzAdmissionDeadline)
		defer cancelAdmission()
		var cancelWire context.CancelFunc
		defer func() {
			if cancelWire != nil {
				cancelWire()
			}
		}()
		startWire = func() context.Context {
			wireCtx, cancelWire = context.WithTimeoutCause(parent, RequestTimeout, errMusicBrainzRequestDeadline)
			return wireCtx
		}
		req = req.WithContext(admissionCtx)
		collector.mu.Lock()
		collector.dispatched, collector.networkFailed = false, false
		collector.preWireError, collector.unavailable = nil, nil
		collector.networkCause = nil
		collector.retryAfter = time.Time{}
		collector.status, collector.lastStatus = 0, 0
		collector.body, collector.contentType = nil, ""
		collector.wireDuration, collector.wireMeasured = 0, false
		collector.mu.Unlock()
	}
	admissionCtx := req.Context()
	defer func() {
		// Keep no duration for cancellation (which exact lookups can redact
		// to a generic network error) or for a response the client never saw.
		if (mandatory || durable) && !exchange.responseUnseen && !errors.Is(resultErr, context.Canceled) {
			collector.mu.Lock()
			collector.wireDuration, collector.wireMeasured = exchange.wireDuration()
			collector.mu.Unlock()
		}
		if collector == nil && probe != nil && resultErr == nil && result != nil &&
			result.StatusCode == http.StatusOK && result.Body != nil {
			probe.exchange = exchange
			return
		}
		exchange.log(admissionCtx, resultErr)
	}()
	public := IsPublicHost(req.URL.Hostname())
	var server [32]byte
	var checkServer func(context.Context) error
	if !public && t.servers != nil {
		server = serverDigest(req.URL)
		if collector != nil && collector.delivery != nil {
			collector.delivery.request.ServerSHA256 = server
			collector.delivery.request.servers = t.servers
		}
		checkServer = func(ctx context.Context) error { return t.servers.check(ctx, server, false) }
		// Avoid entering a busy pool during cooldown. Recheck after the
		// limiters and any slow reservations, before charging a dispatch.
		if err := t.servers.check(admissionCtx, server, true); err != nil {
			if collector != nil {
				collector.mu.Lock()
				collector.preWireError = err
				collector.mu.Unlock()
			}
			closeRequestBody(req)
			return nil, err
		}
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if native, ok := base.(*http.Transport); ok {
		// Native HTTP/1 can replay a GET on a reused connection, and HTTP/2
		// has its own retry loop. Use an empty, one-request HTTP/1 pool
		// without adding a Connection header or changing the shared transport.
		isolated := native.Clone()
		isolated.Protocols = new(http.Protocols)
		isolated.Protocols.SetHTTP1(true)
		isolated.TLSNextProto = nil
		if isolated.TLSClientConfig != nil {
			isolated.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
		defer isolated.CloseIdleConnections()
		base = isolated
	}
	base = provideractivity.ObserveTransportStages(exchangeTransport{base: base, exchange: exchange})
	base = preWireTransport{base: base, wireContext: startWire, checkCatalog: t.checkCatalog, checkServer: checkServer}
	requestTransport := base
	if !public {
		if t.selfHosted != nil || t.sharedSelfHosted != nil {
			requestTransport = selfHostedThrottleTransport{
				base: base, selfHosted: t.selfHosted, shared: t.sharedSelfHosted, exchange: exchange, waitCtx: admissionCtx,
			}
		}
		if t.selfHostedPool != nil {
			// Acquire the shared concurrency permit before spending the optional
			// throttle budget so queued requests cannot pass the throttle while
			// the pool is full and then burst when capacity frees.
			requestTransport = t.selfHostedPool.Transport(requestTransport)
			req = req.WithContext(provideractivity.WithWaitObserver(admissionCtx, exchange.observePoolWait))
		}
	} else if t.gate != nil && t.gate.bodyPool != nil {
		requestTransport = t.gate.bodyPool.Transport(base)
		req = req.WithContext(provideractivity.WithWaitObserver(admissionCtx, exchange.observePoolWait))
	}
	dispatched := false
	roundTrip := func() (*http.Response, error) {
		dispatched = true
		response, roundTripErr := requestTransport.RoundTrip(req)
		if response == nil {
			response = exchange.failedResponse
		}
		if collector != nil {
			collector.mu.Lock()
			preWireError := collector.preWireError
			collector.mu.Unlock()
			if preWireError == nil {
				collector.observeAvailability(wireCtx, response, roundTripErr)
				// A partial or interim HTTP reply can end in EOF before
				// net/http returns a Response. It still precludes a retry.
				if exchange.trace.firstHeaderByte.count != 0 && collector.unavailable != nil {
					collector.unavailable.retryable = false
				}
			}
		}
		if response == nil {
			return nil, roundTripErr
		}
		serverCooldown := response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusServiceUnavailable
		scopedFailure := (mandatory || collector != nil && collector.delivery != nil) && (response.StatusCode < 200 || response.StatusCode >= 300)
		if serverCooldown || scopedFailure {
			now := time.Now()
			if public && t.gate != nil {
				now = t.gate.now()
			}
			until := parseRetryAfter(response.Header.Get("Retry-After"), now, public && !mandatory)
			if scopedFailure {
				collector.mu.Lock()
				collector.retryAfter = until
				collector.mu.Unlock()
			}
			// Observe the server-directed cooldown before the dispatch permit is
			// released so the next dispatch is admitted against it.
			if serverCooldown {
				if public && t.gate != nil {
					t.gate.observeRetryAfter(until, now)
				} else if !public && t.servers != nil && until.After(now) {
					deadline := t.servers.remember(server, until)
					if scopedFailure {
						collector.mu.Lock()
						collector.serverSHA256 = server
						collector.mu.Unlock()
					}
					// The error body cannot affect classification. Release the
					// pool permit before waiting for the durable write.
					if roundTripErr == nil && response.Body != nil && (collector != nil || probe != nil) {
						_ = response.Body.Close()
						response.Body = http.NoBody
					}
					syncCall := collector == nil || collector.delivery == nil
					if err := t.servers.persist(parent, server, deadline, syncCall); err != nil && syncCall {
						return nil, err
					}
				}
			}
		}
		if roundTripErr != nil {
			return nil, roundTripErr
		}
		return response, nil
	}
	var resp *http.Response
	var err error
	if public && t.gate != nil {
		resp, err = t.gate.dispatchRoundTrip(admissionCtx, exchange, roundTrip)
	} else {
		resp, err = roundTrip()
	}
	if err != nil {
		if !dispatched {
			closeRequestBody(req)
		}
		if collector != nil {
			collector.mu.Lock()
			if !collector.dispatched && errors.Is(context.Cause(req.Context()), errMusicBrainzAdmissionDeadline) &&
				(collector.preWireError == nil || errors.Is(collector.preWireError, context.DeadlineExceeded) ||
					errors.Is(collector.preWireError, context.Canceled)) {
				collector.preWireError = ErrLookupAdmissionTimeout
			}
			collector.mu.Unlock()
		}
		if durable || mandatory {
			if public && t.gate != nil && !dispatched {
				// A cooldown may have started while this request waited for
				// the dispatch permit. Prefer deferral over a queue timeout.
				if cooldown := t.gate.cooldownDeferral(req.Context()); cooldown != nil {
					err = cooldown
				}
			}
			var cooldown *LookupCooldownError
			if errors.As(err, &cooldown) {
				collector.mu.Lock()
				if mandatory || !public {
					collector.preWireError = err
				} else {
					collector.preWireError = cooldown
				}
				collector.mu.Unlock()
			}
		}
		return nil, err
	}
	if collector != nil && resp.Body != nil {
		if ((mandatory || collector.delivery != nil && !collector.directLookup) && (resp.StatusCode < 200 || resp.StatusCode >= 300)) ||
			(durable && (resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599))) {
			// The status alone settles the request. Discard its error body.
			_ = resp.Body.Close()
			resp.Body = http.NoBody
			return resp, nil
		}
		exchange.bodyStart = time.Now()
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, ResponseBodyLimit+1))
		exchange.bodyEnd, exchange.bodyFailed = time.Now(), readErr != nil
		closeErr := resp.Body.Close()
		if readErr != nil {
			collector.observeAvailability(wireCtx, resp, readErr)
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
	exchange   *httpExchange
	waitCtx    context.Context
}

func (t selfHostedThrottleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.selfHosted != nil {
		if err := t.exchange.admitRate(t.waitCtx, t.selfHosted.wait); err != nil {
			closeRequestBody(req)
			return nil, err
		}
	}
	if t.shared != nil {
		if err := t.exchange.admitRate(t.waitCtx, t.shared.Wait); err != nil {
			closeRequestBody(req)
			return nil, err
		}
	}
	return t.base.RoundTrip(req)
}

// IsPublicHost reports whether host belongs to the public MusicBrainz service.
// Self-hosted addresses must never consume the public request budget.
func IsPublicHost(host string) bool {
	host = serverHost(host)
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
	if err := waitMusicBrainzRateInterval(ctx, delay); err != nil {
		return err
	}
	g.mu.Lock()
	g.lastDispatch = time.Now()
	g.mu.Unlock()
	return nil
}

func (g *selfHostedGate) wait(ctx context.Context) error {
	if g == nil || g.limiter == nil {
		return nil
	}
	return g.limiter.Wait(ctx)
}

// NewGovernedHTTPClient constructs the shared HTTP transport used by the
// connectivity checker and the provider.
func NewGovernedHTTPClient(gate *PublicRateGate) *http.Client {
	return NewCatalogHTTPClient(gate, nil, nil)
}

// SelfHostedHTTPLimit caps concurrent requests across all self-hosted clients.
func SelfHostedHTTPLimit(backgroundJobs int) int {
	return min(backgroundJobs, 4)
}

// NewCatalogHTTPClient checks the live catalog policy after queue and rate admission.
func NewCatalogHTTPClient(gate *PublicRateGate, pool *providerpool.Pool, check func(context.Context) error) *http.Client {
	return NewCatalogHTTPClientWithCooldown(gate, pool, check, nil)
}

// NewCatalogHTTPClientWithCooldown shares server deadlines across all clients
// using this transport, including connectivity probes without a collector.
func NewCatalogHTTPClientWithCooldown(gate *PublicRateGate, pool *providerpool.Pool, check func(context.Context) error, store ServerCooldownStore) *http.Client {
	return &http.Client{
		Transport: &governedTransport{base: http.DefaultTransport, gate: gate, selfHostedPool: pool, checkCatalog: check, servers: &serverCooldowns{store: store}},
		Timeout:   RequestTimeout,
	}
}
