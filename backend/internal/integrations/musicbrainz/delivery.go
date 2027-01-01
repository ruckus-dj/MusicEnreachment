package musicbrainz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrDispatchUsed means this River job already sent a different request.
	// Only a successor can send the next page, even after a lost ACK.
	ErrDispatchUsed      = errors.New("musicbrainz dispatch already used")
	ErrDeliveryDeferred  = errors.New("musicbrainz delivery deferred")
	ErrDeliveryDeadline  = errors.New("musicbrainz delivery deadline reached")
	ErrAttemptsExhausted = errors.New("musicbrainz request attempt limit reached")
)

// DeliveryRequest identifies a request within the executor's fenced operation.
// Fingerprint includes the configuration, scope, request variant and page.
type DeliveryRequest struct {
	Fingerprint  string
	Kind         string
	MaxAttempts  int
	Deadline     time.Time
	ServerSHA256 [32]byte
	servers      *serverCooldowns
}

// DeliveryOutcome is a private checkpoint, never a log entry. Payload holds
// only a validated successful page. Reason is a fixed code, never error text.
type DeliveryOutcome struct {
	Attempt      int
	Status       int
	Reason       string
	Payload      []byte
	Replacement  string
	RetryAfter   time.Time
	Unavailable  bool
	ServerSHA256 [32]byte
}

// DeliveryExecutor fences every method against stale deliveries. Replay returns
// nil, nil for a pending request. ReserveAttempt atomically claims that request
// and returns its one-based dispatch count. Retry persists the decision and
// enqueues its successor atomically. Attempt zero denotes an unsent request
// (continuation or cooldown), never a charge against the request budget.
// ErrDeliveryDeferred may also signal an already superseded delivery.
type DeliveryExecutor interface {
	Replay(context.Context, DeliveryRequest) (*DeliveryOutcome, error)
	ReserveAttempt(context.Context, DeliveryRequest) (int, error)
	Complete(context.Context, DeliveryRequest, DeliveryOutcome) error
	Retry(context.Context, DeliveryRequest, DeliveryOutcome, time.Time) error
	Fail(context.Context, DeliveryRequest, DeliveryOutcome) error
}

type DeliveryOptions struct {
	Scope       string
	MaxAttempts int
	Deadline    time.Time
	Now         func() time.Time
}

type deliveryKey struct{}
type requestLimitsKey struct{}
type restoreTicketKey struct{}

// WithTicketReservation installs a pre-wire reservation whose original
// authority is restored by the executor before replay. Other checks (notably
// attempt debits) must never be repeated to reconstruct a saved response.
func WithTicketReservation(ctx context.Context, reserve func(context.Context) error) context.Context {
	return context.WithValue(WithPreWireCheck(ctx, reserve), restoreTicketKey{}, reserve)
}

type requestLimits struct {
	attempts  int
	deadline  time.Time
	notBefore time.Time
}

// WithRequestLimits narrows the budget of one lookup without replacing the
// shared dispatch allowance or shortening the lifetime of other requests.
func WithRequestLimits(ctx context.Context, attempts int, deadline, notBefore time.Time) context.Context {
	limits, _ := ctx.Value(requestLimitsKey{}).(requestLimits)
	if attempts > 0 && (limits.attempts <= 0 || attempts < limits.attempts) {
		limits.attempts = attempts
	}
	if !deadline.IsZero() && (limits.deadline.IsZero() || deadline.Before(limits.deadline)) {
		limits.deadline = deadline
	}
	if notBefore.After(limits.notBefore) {
		limits.notBefore = notBefore
	}
	return context.WithValue(ctx, requestLimitsKey{}, limits)
}

func HasDelivery(ctx context.Context) bool {
	_, ok := ctx.Value(deliveryKey{}).(*deliveryState)
	return ok
}

type deliveryState struct {
	executor DeliveryExecutor
	options  DeliveryOptions
	mu       sync.Mutex
	claimed  bool
	deferred atomic.Bool
}

// WithDelivery creates one shared dispatch allowance for this delivery.
func WithDelivery(ctx context.Context, executor DeliveryExecutor, options DeliveryOptions) context.Context {
	if options.Now == nil {
		options.Now = time.Now
	}
	return context.WithValue(ctx, deliveryKey{}, &deliveryState{executor: executor, options: options})
}

func DeliveryDeferred(ctx context.Context) bool {
	state, _ := ctx.Value(deliveryKey{}).(*deliveryState)
	return state != nil && state.deferred.Load()
}

type deliveryRequest struct {
	*deliveryState
	request    DeliveryRequest
	attempt    int
	path       string
	reserveErr error
}

// Serialize branches sharing a delivery so a second branch cannot enqueue a
// continuation before the first branch has committed its outcome.
func (p *Provider) prepareDelivery(ctx context.Context, state *deliveryState, c *responseCollector, path string, query url.Values) (int, bool, error) {
	state.mu.Lock()
	d := &deliveryRequest{deliveryState: state, path: path}
	c.delivery = d // finishDelivery releases the lock, including on replay.
	if state.deferred.Load() {
		return 0, true, ErrDeliveryDeferred
	}
	if err := ctx.Err(); err != nil {
		return 0, true, err
	}
	if state.executor == nil {
		return 0, true, errors.New("missing musicbrainz delivery executor")
	}
	limit := state.options.MaxAttempts
	if limit <= 0 || limit > 3 {
		limit = 3
	}
	limits, _ := ctx.Value(requestLimitsKey{}).(requestLimits)
	if limits.attempts > 0 {
		limit = min(limit, limits.attempts)
	}
	deadline := state.options.Deadline
	if !limits.deadline.IsZero() && (deadline.IsZero() || limits.deadline.Before(deadline)) {
		deadline = limits.deadline
	}
	variant := c.kind.label()
	if probe, _ := ctx.Value(recordingProbeKey{}).(bool); probe {
		limit = 1
		variant += "/probe"
	}
	if c.mandatoryArtistSearch {
		variant += "/mandatory"
	}
	hash := sha256.New()
	for _, part := range []string{state.options.Scope, p.identity, p.endpoint, variant, path, query.Encode()} {
		_, _ = hash.Write([]byte(url.QueryEscape(part)))
		_, _ = hash.Write([]byte{0})
	}
	d.request = DeliveryRequest{
		Fingerprint: hex.EncodeToString(hash.Sum(nil)), Kind: c.kind.label(),
		MaxAttempts: limit, Deadline: deadline,
	}
	saved, err := state.executor.Replay(ctx, d.request)
	if errors.Is(err, ErrDispatchUsed) {
		state.claimed = true
	} else if err != nil {
		return 0, true, err
	}
	if saved != nil {
		restore, _ := ctx.Value(restoreTicketKey{}).(func(context.Context) error)
		if c.kind == requestReleaseRecordingBrowse && (saved.Reason == "ok" || saved.Unavailable) {
			restore, _ = ctx.Value(preWireCheckKey{}).(func(context.Context) error)
		}
		if restore != nil {
			if err := restore(ctx); err != nil {
				return 0, true, err
			}
		}
		if saved.Reason != "ok" {
			if saved.Status == http.StatusTooManyRequests || saved.Status == http.StatusServiceUnavailable {
				if IsPublicHost(endpointHost(p.endpoint)) {
					p.gate.observeRetryAfter(saved.RetryAfter, p.gate.now())
				} else if endpoint, err := url.Parse(p.endpoint); err == nil && p.servers != nil {
					p.servers.remember(serverDigest(endpoint), saved.RetryAfter)
				}
			}
			return 0, true, saved.failure(path, limit)
		}
		if saved.Status < 200 || saved.Status >= 300 || c.directLookup && saved.Status != http.StatusOK ||
			len(saved.Payload) == 0 || len(saved.Payload) > ResponseBodyLimit {
			return 0, true, ErrInvalidResponse
		}
		c.add(saved.Payload, "application/json")
		return saved.Status, true, nil
	}
	now := state.options.Now()
	if d.expired(now) {
		return 0, true, ErrDeliveryDeadline
	}
	if limits.notBefore.After(now) {
		return 0, true, d.cooldown(ctx, limits.notBefore)
	}
	if state.claimed {
		// A continuation bypasses the transport's pre-wire priority check.
		// Yield before transferring ownership so Published retains its journal.
		if background, _ := ctx.Value(backgroundCheckKey{}).(func(context.Context) error); background != nil {
			if err := background(ctx); err != nil {
				return 0, true, err
			}
		}
		return 0, true, d.schedule(ctx, DeliveryOutcome{Reason: "continuation"}, now)
	}
	return 0, false, nil
}

func (d *deliveryRequest) expired(at time.Time) bool {
	return !d.request.Deadline.IsZero() && !at.Before(d.request.Deadline)
}

// Called only at the innermost admission boundary, after every limiter and
// freshness check. The executor must enforce the same bounds under its fence.
func (d *deliveryRequest) reserve(ctx context.Context) error {
	if d.expired(d.options.Now()) {
		return ErrDeliveryDeadline
	}
	attempt, err := d.executor.ReserveAttempt(ctx, d.request)
	if err != nil {
		d.reserveErr = err
		return err
	}
	if attempt < 1 || attempt > d.request.MaxAttempts {
		return errors.New("invalid musicbrainz delivery attempt")
	}
	d.claimed = true
	d.attempt = attempt
	return nil
}

func (d *deliveryRequest) cooldown(ctx context.Context, at time.Time) error {
	if d.expired(at) {
		return ErrDeliveryDeadline
	}
	return d.schedule(ctx, DeliveryOutcome{Reason: "cooldown", RetryAfter: at}, at)
}

func (d *deliveryRequest) schedule(ctx context.Context, outcome DeliveryOutcome, at time.Time) error {
	if err := d.executor.Retry(ctx, d.request, outcome, at); err != nil {
		return err
	}
	return ErrDeliveryDeferred
}

// Finalize after page validation and after returning all HTTP permits. Never
// expose an uncommitted result, even if persistence fails after a valid body.
func finishDelivery[T any](ctx context.Context, c *responseCollector, output *T, failure *error) {
	d := c.delivery
	if d == nil {
		return
	}
	defer d.mu.Unlock()
	if recovered := recover(); recovered != nil {
		panic(recovered)
	}
	*failure = d.finish(ctx, c, *failure)
	if *failure != nil {
		var zero T
		*output = zero
		if errors.Is(*failure, ErrDeliveryDeferred) {
			d.deferred.Store(true)
		}
	}
}

func (d *deliveryRequest) finish(ctx context.Context, c *responseCollector, failure error) error {
	if d.reserveErr != nil {
		var blocked *ServerCooldownError
		if errors.As(d.reserveErr, &blocked) {
			// The executor rolled back the reservation, including any probe.
			return d.cooldown(ctx, blocked.Until)
		}
		// An admission deadline must not hide an uncertain journal commit.
		return d.reserveErr
	}
	if d.attempt == 0 {
		var cooldown *LookupCooldownError
		if errors.As(failure, &cooldown) {
			at := MandatoryArtistSearchRetryAfter(failure)
			if at.IsZero() {
				at = d.options.Now().Add(cooldown.Remaining)
			}
			return d.cooldown(ctx, at)
		}
		if errors.Is(failure, ErrLookupAdmissionTimeout) && !d.request.Deadline.IsZero() {
			return d.cooldown(ctx, d.options.Now().Add(time.Second))
		}
		return failure
	}
	outcome := DeliveryOutcome{Attempt: d.attempt, Status: c.lastStatus, RetryAfter: c.retryAfter, ServerSHA256: c.serverSHA256}
	if failure == nil {
		outcome.Reason = "ok"
		outcome.Payload = c.last()
		return d.executor.Complete(ctx, d.request, outcome)
	}
	outcome.Reason, _, _ = FailureDiagnostic(failure)
	outcome.Unavailable = errors.Is(failure, ErrTemporarilyUnavailable)
	var replacement *EntityReplacementError
	switch {
	case errors.As(failure, &replacement):
		outcome.Reason = "replacement"
		outcome.Replacement = replacement.ToMBID
	case errors.Is(failure, ErrInvalidArtistBrowseResponse):
		outcome.Reason = "invalid_artist_browse"
	case outcome.Reason == "":
		outcome.Reason = "invalid_response"
	}
	if ctx.Err() == nil && outcome.Status == 0 && RetryableTransportFailure(failure) && d.attempt < d.request.MaxAttempts {
		delay := 5 * time.Second
		if d.attempt == 2 {
			delay = 30 * time.Second
		}
		at := d.options.Now().Add(delay + time.Duration(rand.Int64N(int64(delay/10)+1)))
		if !d.expired(at) {
			return d.schedule(ctx, outcome, at)
		}
	}
	if err := d.executor.Fail(ctx, d.request, outcome); err != nil {
		return err
	}
	return c.withFailureDuration(ctx, outcome.failure(d.path, d.request.MaxAttempts))
}

// A settled error cannot grant a caller another attempt. Reconstruct only
// typed, safe facts, including replacement MBIDs instead of Location headers.
func (o DeliveryOutcome) failure(path string, limit int) error {
	var err error
	switch o.Reason {
	case "replacement":
		kind, id, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		if !ok || !validMBID(o.Replacement) {
			return ErrInvalidResponse
		}
		err = &EntityReplacementError{Kind: kind, FromMBID: strings.ToLower(id), ToMBID: o.Replacement}
	case "not_found":
		err = ErrEntityNotFound
	case "invalid_artist_browse":
		err = ErrInvalidArtistBrowseResponse
	case "empty_response":
		err = ErrEmptyResponse
	case "http_status":
		err = &httpStatusError{status: o.Status}
	case "network_failure", "http_deadline":
		err = errNetworkFailure
	case "cancelled":
		err = context.Canceled
	default:
		err = ErrInvalidResponse
	}
	if o.Unavailable {
		reason := "Could not connect to MusicBrainz reliably."
		switch o.Reason {
		case "http_deadline":
			reason = "The MusicBrainz request timed out."
		case "http_status":
			reason = err.Error()
		}
		err = &availabilityError{code: o.Reason, status: o.Status, reason: reason}
	}
	if o.Status == 0 && o.Unavailable && o.Attempt == limit && (o.Reason == "http_deadline" || o.Reason == "network_failure") {
		err = errors.Join(ErrAttemptsExhausted, err)
	}
	if !o.RetryAfter.IsZero() {
		err = &mandatoryArtistSearchRetryAfterError{err: err, until: o.RetryAfter}
	}
	return dispatchFailure{err}
}
