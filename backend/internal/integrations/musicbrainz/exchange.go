package musicbrainz

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

type requestKind uint8

const (
	requestUnknown requestKind = iota
	requestArtistLookup
	requestReleaseLookup
	requestRecordingLookup
	requestArtistSearch
	requestReleaseSearch
	requestRecordingSearch
	requestArtistReleaseBrowse
	requestGroupReleaseBrowse
	requestReleaseRecordingBrowse
	requestGenrePage
	requestConnectivity
)

func (k requestKind) label() string {
	switch k {
	case requestArtistLookup:
		return "artist_lookup"
	case requestReleaseLookup:
		return "release_lookup"
	case requestRecordingLookup:
		return "recording_lookup"
	case requestArtistSearch:
		return "artist_search"
	case requestReleaseSearch:
		return "release_search"
	case requestRecordingSearch:
		return "recording_search"
	case requestArtistReleaseBrowse:
		return "artist_release_browse"
	case requestGroupReleaseBrowse:
		return "release_group_browse"
	case requestReleaseRecordingBrowse:
		return "release_recording_browse"
	case requestGenrePage:
		return "genre_page"
	case requestConnectivity:
		return "connectivity"
	default:
		return "unknown"
	}
}

var nextExchangeID atomic.Uint64

type exchangeWait struct {
	observed bool
	elapsed  time.Duration
}

func (w *exchangeWait) add(elapsed time.Duration) {
	w.observed = true
	w.elapsed += elapsed
}

// probeExchange lets the connectivity check report its existing bounded read
// without moving the read into the transport or wrapping the response body.
// The probe never follows redirects and Do calls RoundTrip synchronously.
type probeExchange struct{ exchange *httpExchange }
type probeExchangeKey struct{}

type httpExchange struct {
	id             uint64
	started        time.Time
	kind           requestKind
	pool           exchangeWait
	pacing         exchangeWait
	dispatch       exchangeWait
	rate           exchangeWait
	wireStart      time.Time
	wireEnd        time.Time
	wireCtx        context.Context
	wireReturnErr  error
	responseSeen   bool
	responseUnseen bool
	failedResponse *http.Response
	status         int
	basicAttached  bool
	basicChallenge bool
	responseProto  int
	trace          exchangePhases
	bodyStart      time.Time
	bodyEnd        time.Time
	bodyFailed     bool
}

// Measure the rate gate as a whole; a gate may serialize callers or use an
// opaque waiter in addition to its observable timer sleeps.
func (e *httpExchange) admitRate(ctx context.Context, wait func(context.Context) error) error {
	started := time.Now()
	err := wait(ctx)
	e.rate.add(time.Since(started))
	return err
}

func (e *httpExchange) observePoolWait(stage provideractivity.Stage, elapsed time.Duration) {
	switch stage {
	case provideractivity.StageWaitingHTTPSlot:
		e.pool.add(elapsed)
	case provideractivity.StageWaitingRateLimit:
		e.pacing.add(elapsed)
	}
}

type exchangeTransport struct {
	base     http.RoundTripper
	exchange *httpExchange
}

func (t exchangeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	e := t.exchange
	e.wireCtx = req.Context()
	deadline, _ := e.wireCtx.Deadline()
	trace := &exchangeTrace{deadline: deadline}
	req = req.WithContext(httptrace.WithClientTrace(e.wireCtx, trace.hooks()))
	e.basicAttached = strings.HasPrefix(req.Header.Get("Authorization"), "Basic ")
	e.wireStart = time.Now()
	resp, err := t.base.RoundTrip(req)
	returnedAt := time.Now()
	// Decide whether status was observable here, not after reading the body:
	// a later body cancellation must not erase already observed headers.
	e.wireReturnErr = e.wireCtx.Err()
	if e.wireReturnErr == nil && !deadline.IsZero() && !returnedAt.Before(deadline) {
		e.wireReturnErr = context.DeadlineExceeded
	}
	if resp != nil && err != nil {
		// Pool wrappers may discard the response on error. Keep its status
		// and cooldown hint through classification, never the body or URL.
		e.failedResponse = &http.Response{StatusCode: resp.StatusCode, Header: http.Header{
			"Retry-After": {resp.Header.Get("Retry-After")},
		}}
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	if resp != nil && e.wireReturnErr == nil {
		e.status = resp.StatusCode
		if resp.StatusCode == http.StatusUnauthorized {
			e.responseProto = resp.ProtoMajor
			for _, challenge := range resp.Header.Values("WWW-Authenticate") {
				scheme, _, _ := strings.Cut(strings.TrimSpace(challenge), " ")
				e.basicChallenge = e.basicChallenge || strings.EqualFold(scheme, "Basic")
			}
		}
	}
	e.responseSeen = resp != nil
	e.responseUnseen = resp != nil && (e.wireReturnErr != nil || err != nil)
	e.trace = trace.freeze()
	// Bound the duration by the snapshot so every included callback falls within it.
	e.wireEnd = time.Now()
	return resp, err
}

// wireDuration includes the bounded body read when it happened, but not
// admission, decoding, or scheduling. Zero is a valid observation.
func (e *httpExchange) wireDuration() (time.Duration, bool) {
	if e.wireStart.IsZero() || e.wireEnd.IsZero() {
		return 0, false
	}
	end := e.wireEnd
	if !e.bodyEnd.IsZero() {
		end = e.bodyEnd
	}
	return end.Sub(e.wireStart), true
}

func (e *httpExchange) log(ctx context.Context, err error) {
	reason := "ok"
	switch {
	case e.wireStart.IsZero():
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
			reason = "admission_deadline"
		case errors.Is(err, context.Canceled):
			reason = "cancelled"
		default:
			reason = "not_dispatched"
		}
	case e.wireEnd.IsZero():
		reason = "exchange_incomplete"
	case errors.Is(e.wireReturnErr, context.DeadlineExceeded):
		reason = "http_deadline"
	case errors.Is(e.wireReturnErr, context.Canceled):
		reason = "cancelled"
	case err != nil && isRequestTimeout(e.wireCtx, err):
		reason = "http_deadline"
	case errors.Is(err, context.Canceled):
		reason = "cancelled"
	case e.bodyFailed:
		reason = "body_read_failed"
	case err != nil && !e.bodyEnd.IsZero():
		reason = "body_close_failed"
	case err != nil:
		reason = "network_failure"
	case e.status != 0 && e.status != http.StatusOK:
		// Record non-200 as a distinct HTTP outcome, not a provider verdict.
		// Search and browse can still accept a valid payload on another 2xx.
		reason = "http_status"
	}

	attrs := []any{
		"correlation_id", e.id, "request_kind", e.kind.label(), "reason", reason,
		"transport_entered", !e.wireStart.IsZero(), "response_received", e.responseSeen,
		"response_late", e.responseSeen && e.wireReturnErr != nil,
		"duration_us", time.Since(e.started).Microseconds(),
	}
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok {
		attrs = append(attrs, "diagnostic_ref", stamp.Reference())
	}
	// WroteRequest observes local writes, including buffered writes. It cannot
	// establish that the server received the request.
	if e.trace.wroteRequest.count == 0 {
		attrs = append(attrs, "wrote_request_trace", "unknown")
	} else {
		attrs = append(attrs, "wrote_request_trace", "observed",
			"wrote_request_success_count", e.trace.writeSuccesses,
			"wrote_request_error_count", e.trace.wroteRequest.count-e.trace.writeSuccesses)
	}
	if e.trace.firstHeaderByte.count > 0 {
		attrs = append(attrs, "first_response_header_byte_count", e.trace.firstHeaderByte.count)
	}
	if e.status >= 100 && e.status <= 599 {
		attrs = append(attrs, "status", e.status)
	}
	if duration, observed := e.wireDuration(); observed {
		attrs = append(attrs, "wire_duration_us", duration.Microseconds())
	}
	logger := slog.Default()
	if logger.Enabled(ctx, slog.LevelDebug) {
		attrs = e.debugAttrs(ctx, attrs)
	}
	level := slog.LevelInfo
	if e.status == http.StatusUnauthorized {
		level = slog.LevelWarn
		// Never log the header, challenge realm, URL or response body.
		attrs = append(attrs, "basic_attached", e.basicAttached, "basic_challenge", e.basicChallenge,
			"auth_header_events", e.trace.authHeader.count, "http_major", e.responseProto)
	}
	logger.Log(ctx, level, "musicbrainz HTTP exchange completed", attrs...)
}

func (e *httpExchange) debugAttrs(ctx context.Context, attrs []any) []any {
	attrs = append(attrs, "started_at", e.started.UTC())
	if delivery, ok := provideractivity.DeliveryFromContext(ctx); ok {
		attrs = append(attrs, "job_id", delivery.RiverJobID, "attempt", delivery.Attempt)
		if delivery.OperationID != uuid.Nil {
			attrs = append(attrs, "operation_id", delivery.OperationID, "execution_epoch", delivery.ExecutionEpoch)
		}
		if !delivery.AttemptedAt.IsZero() {
			attrs = append(attrs, "attempted_at", delivery.AttemptedAt.UTC())
		}
	}
	for _, wait := range []struct {
		field string
		value exchangeWait
	}{
		{"pool_wait_us", e.pool}, {"pool_pacing_wait_us", e.pacing},
		{"dispatch_slot_wait_us", e.dispatch}, {"rate_admission_us", e.rate},
	} {
		if wait.value.observed {
			attrs = append(attrs, wait.field, wait.value.elapsed.Microseconds())
		}
	}
	if !e.wireStart.IsZero() {
		attrs = append(attrs, "stage", string(provideractivity.StageHTTPRequest))
	}
	if _, observed := e.wireDuration(); observed {
		if !e.bodyEnd.IsZero() {
			attrs = append(attrs, "body_read_us", e.bodyEnd.Sub(e.bodyStart).Microseconds())
		}
		attrs = e.trace.appendAttrs(attrs, e.wireStart)
	}
	return attrs
}

// Keep only the first timestamp and a count for each hook. We don't keep
// addresses, errors, payload, or a potentially unbounded history of dials.
type traceEvent struct {
	at    time.Time
	count uint64
}

func (e *traceEvent) record(now time.Time) {
	if e.count == 0 {
		e.at = now
	}
	e.count++
}

type exchangePhases struct {
	dnsStart, dnsDone, connectStart, connectDone, tlsStart, tlsDone traceEvent
	gotConn, wroteRequest, firstHeaderByte                          traceEvent
	authHeader                                                      traceEvent
	writeSuccesses                                                  uint64
	reused, writeOK                                                 bool
}

type exchangeTrace struct {
	mu       sync.Mutex
	frozen   bool
	deadline time.Time
	phases   exchangePhases
}

func (t *exchangeTrace) record(event *traceEvent, flag *bool, value bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.frozen || (!t.deadline.IsZero() && !now.Before(t.deadline)) {
		return
	}
	event.record(now)
	if event == &t.phases.wroteRequest && value {
		t.phases.writeSuccesses++
	}
	if flag != nil {
		*flag = value
	}
}

func (t *exchangeTrace) freeze() exchangePhases {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.frozen = true
	return t.phases
}

func (t *exchangeTrace) hooks() *httptrace.ClientTrace {
	p := &t.phases
	return &httptrace.ClientTrace{
		WroteHeaderField: func(key string, _ []string) {
			if strings.EqualFold(key, "Authorization") {
				t.record(&p.authHeader, nil, false)
			}
		},
		DNSStart:             func(httptrace.DNSStartInfo) { t.record(&p.dnsStart, nil, false) },
		DNSDone:              func(httptrace.DNSDoneInfo) { t.record(&p.dnsDone, nil, false) },
		ConnectStart:         func(_, _ string) { t.record(&p.connectStart, nil, false) },
		ConnectDone:          func(_, _ string, _ error) { t.record(&p.connectDone, nil, false) },
		TLSHandshakeStart:    func() { t.record(&p.tlsStart, nil, false) },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { t.record(&p.tlsDone, nil, false) },
		GotConn:              func(info httptrace.GotConnInfo) { t.record(&p.gotConn, &p.reused, info.Reused) },
		WroteRequest:         func(info httptrace.WroteRequestInfo) { t.record(&p.wroteRequest, &p.writeOK, info.Err == nil) },
		GotFirstResponseByte: func() { t.record(&p.firstHeaderByte, nil, false) },
	}
}

func (p exchangePhases) appendAttrs(attrs []any, wireStart time.Time) []any {
	replay := p.gotConn.count > 1 || p.wroteRequest.count > 1 || p.firstHeaderByte.count > 1
	for _, phase := range []struct {
		name        string
		start, done traceEvent
	}{
		{"dns", p.dnsStart, p.dnsDone}, {"connect", p.connectStart, p.connectDone}, {"tls", p.tlsStart, p.tlsDone},
	} {
		if phase.start.count > 0 || phase.done.count > 0 {
			attrs = append(attrs, phase.name+"_starts", phase.start.count, phase.name+"_dones", phase.done.count)
		}
		// With concurrent dials or replays, counts are meaningful but a
		// single elapsed interval may pair unrelated callbacks.
		if !replay && phase.start.count == 1 && phase.done.count == 1 && !phase.done.at.Before(phase.start.at) {
			attrs = append(attrs, phase.name+"_us", phase.done.at.Sub(phase.start.at).Microseconds())
		}
	}
	if p.gotConn.count > 0 {
		attrs = append(attrs, "got_conn_count", p.gotConn.count)
		if p.gotConn.count == 1 {
			attrs = append(attrs, "connection_reused", p.reused)
		}
	}
	if p.wroteRequest.count > 0 {
		attrs = append(attrs, "wrote_request_count", p.wroteRequest.count)
		if !replay {
			// WroteRequest can represent a buffered write, not a TCP byte.
			attrs = append(attrs, "wrote_request_us", p.wroteRequest.at.Sub(wireStart).Microseconds(), "wrote_request_ok", p.writeOK)
		}
	}
	if p.firstHeaderByte.count > 0 && !replay {
		// Can be an interim HTTP/1 response or HTTP/2 header assembly.
		attrs = append(attrs, "first_response_header_byte_us", p.firstHeaderByte.at.Sub(wireStart).Microseconds())
		if p.wroteRequest.count == 1 && p.writeOK && !p.firstHeaderByte.at.Before(p.wroteRequest.at) {
			attrs = append(attrs, "wrote_request_to_first_response_header_byte_us", p.firstHeaderByte.at.Sub(p.wroteRequest.at).Microseconds())
		}
	}
	return attrs
}
