package musicbrainz

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const emptyArtistSearchPage = `{"count":0,"offset":0,"created":"2020-01-01T00:00:00Z","artists":[]}`

func TestMandatoryArtistSearchClassifiesTypedNetworkFailures(t *testing.T) {
	const upstreamDetail = "untrusted upstream diagnostic"
	temporaryDNS := &net.DNSError{Err: upstreamDetail, Name: "provider.invalid", IsTemporary: true}
	for _, tc := range []struct {
		name        string
		cause       error
		diagnostic  string
		retry       bool
		legacyRetry bool
	}{
		{name: "temporary DNS", cause: temporaryDNS, diagnostic: "network_failure", retry: true},
		{name: "wrapped temporary DNS", cause: &net.OpError{Op: "dial", Err: temporaryDNS}, diagnostic: "network_failure", retry: true},
		{name: "DNS no such host", cause: &net.DNSError{Err: upstreamDetail, IsNotFound: true}, diagnostic: "network_failure"},
		{name: "permanent DNS unreachable", cause: &net.DNSError{Err: upstreamDetail, UnwrapErr: syscall.ENETUNREACH}, diagnostic: "network_failure", legacyRetry: true},
		{name: "DNS misconfiguration", cause: &net.DNSError{Err: upstreamDetail}, diagnostic: "network_failure"},
		{name: "DNS cancellation", cause: &net.DNSError{Err: upstreamDetail, IsTemporary: true, UnwrapErr: context.Canceled}, diagnostic: "cancelled"},
		{name: "connection refused", cause: &net.OpError{Op: "dial", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}, diagnostic: "network_failure", retry: true, legacyRetry: true},
		{name: "connection reset", cause: &net.OpError{Op: "read", Err: syscall.ECONNRESET}, diagnostic: "network_failure", retry: true, legacyRetry: true},
		{name: "invalid network operation", cause: &net.OpError{Op: "dial", Err: syscall.EINVAL}, diagnostic: "network_failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, err := NewProvider(ProviderOptions{
				BaseURL: "https://provider.invalid",
				HTTPClient: &http.Client{Transport: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
					return nil, tc.cause
				})},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.SearchArtists(WithMandatoryArtistSearchDispatch(t.Context()), "artist", 0, 1)
			code, status, safe := FailureDiagnostic(err)
			if code != tc.diagnostic || status != 0 || RetryableTransportFailure(err) != tc.retry ||
				errors.Is(err, ErrTemporarilyUnavailable) != tc.retry || !errors.Is(err, tc.cause) {
				t.Fatalf("diagnostic=%q/%d, retry=%t, err=%v",
					code, status, errors.Is(err, ErrTemporarilyUnavailable), err)
			}
			if strings.Contains(err.Error(), upstreamDetail) || strings.Contains(safe, upstreamDetail) {
				t.Fatal("upstream detail leaked into diagnostics")
			}
			_, err = p.SearchArtists(t.Context(), "artist", 0, 1)
			if errors.Is(err, ErrTemporarilyUnavailable) != tc.legacyRetry {
				t.Fatalf("interactive retry classification changed: %v", err)
			}
			ctx := WithDurableLookupRetries(WithMandatoryArtistSearchDispatch(t.Context()))
			_, err = p.LookupArtist(ctx, "11111111-1111-4111-8111-111111111111")
			if errors.Is(err, ErrTemporarilyUnavailable) != tc.legacyRetry {
				t.Fatalf("lookup retry classification changed: %v", err)
			}
		})
	}
}

func TestMandatoryArtistSearchSingleHTTPStatus(t *testing.T) {
	date := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		status    int
		header    string
		temporary bool
		exact     time.Time
		delta     time.Duration
	}{
		{name: "rate limited", status: 429, header: "120", temporary: true, delta: 120 * time.Second},
		{name: "maintenance", status: 503, header: date.Format(http.TimeFormat), temporary: true, exact: date},
		{name: "invalid retry hint", status: 502, header: "-3", temporary: true},
		{name: "zero retry hint", status: 500, header: "0", temporary: true},
		{name: "unauthorized", status: 401},
		{name: "forbidden", status: 403},
		{name: "redirect", status: 307},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var sends atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if sends.Add(1) != 1 || r.URL.Path != "/ws/2/artist/" {
					t.Errorf("unexpected request to %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/ws/2/should-not-follow")
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()
			p, err := NewProvider(ProviderOptions{BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			journal := &browseJournal{saved: make(map[string]DeliveryOutcome), attempts: make(map[string]int)}
			for range 2 {
				ctx := WithDelivery(WithMandatoryArtistSearchDispatch(t.Context()), journal, DeliveryOptions{})
				_, err = p.SearchArtists(ctx, "artist", 0, 1)
				code, status, _ := FailureDiagnostic(err)
				if sends.Load() != 1 || DeliveryDeferred(ctx) || !TerminalRequestFailure(err) || code != "http_status" ||
					status != tc.status || errors.Is(err, ErrTemporarilyUnavailable) != tc.temporary {
					t.Fatalf("sends=%d code=%q status=%d err=%v", sends.Load(), code, status, err)
				}
			}
			retryAfter := MandatoryArtistSearchRetryAfter(err)
			switch {
			case !tc.exact.IsZero():
				if !retryAfter.Equal(tc.exact) {
					t.Fatalf("Retry-After=%v, want %v", retryAfter, tc.exact)
				}
			case tc.delta > 0 || tc.header == "0":
				if retryAfter.Before(start.Add(tc.delta)) || retryAfter.After(time.Now().Add(tc.delta)) {
					t.Fatalf("unexpected Retry-After=%v from %v + %v", retryAfter, start, tc.delta)
				}
			default:
				if !retryAfter.IsZero() {
					t.Fatalf("unexpected Retry-After=%v", retryAfter)
				}
			}
		})
	}
}

func TestMandatoryArtistSearchNativeDispatchUsesFreshHTTP1(t *testing.T) {
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			var sends atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const wantProtocol = "HTTP/1.1"
				send := sends.Add(1)
				if r.Proto != wantProtocol {
					t.Errorf("send %d protocol=%q, want %q", send, r.Proto, wantProtocol)
				}
				if r.Header.Get("Connection") != "" || r.Header.Get("Idempotency-Key") != "" {
					t.Error("attempt control leaked into request headers")
				}
				if send == 2 {
					// Close after receiving the request and before sending a response.
					// A GET on a previously used HTTP/1 connection can be replayed.
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Errorf("hijack scoped request: %v", err)
						return
					}
					_ = conn.Close()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, emptyArtistSearchPage)
			}))
			server.EnableHTTP2 = protocol == "HTTP/2.0"
			server.StartTLS()
			defer server.Close()
			p, err := NewProvider(ProviderOptions{BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.SearchArtists(t.Context(), "warm up", 0, 1); err != nil {
				t.Fatal(err)
			}
			var checked, connects, writes atomic.Int32
			ctx := WithPreWireCheck(WithMandatoryArtistSearchDispatch(t.Context()), func(context.Context) error {
				checked.Add(1)
				return nil
			})
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) {
					connects.Add(1)
					if info.Reused || checked.Load() != 1 {
						t.Errorf("GotConn reused=%t, pre-wire calls=%d", info.Reused, checked.Load())
					}
				},
				WroteRequest: func(httptrace.WroteRequestInfo) { writes.Add(1) },
			})
			_, err = p.SearchArtists(ctx, "mandatory", 0, 1)
			code, _, _ := FailureDiagnostic(err)
			if code != "network_failure" || !errors.Is(err, ErrTemporarilyUnavailable) ||
				sends.Load() != 2 || connects.Load() != 1 || writes.Load() != 1 {
				t.Fatalf("code=%q err=%v sends=%d connects=%d writes=%d",
					code, err, sends.Load(), connects.Load(), writes.Load())
			}
			if _, err := p.SearchArtists(t.Context(), "interactive again", 0, 1); err != nil {
				t.Fatal(err)
			}
			if sends.Load() != 3 {
				t.Fatalf("total sends=%d, want 3", sends.Load())
			}
		})
	}
}

func TestMandatoryArtistSearchDefersPublicCooldownBeforePreWire(t *testing.T) {
	now := time.Now()
	waiter := &countingRequestWaiter{}
	gate := NewPublicRateGateWithWaiter(waiter, func() time.Time { return now })
	calls := 0
	base := musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {"120"}},
			Body:       http.NoBody,
		}, nil
	})
	p, err := NewProvider(ProviderOptions{PublicGate: gate, HTTPClient: &http.Client{Transport: base}})
	if err != nil {
		t.Fatal(err)
	}
	preWireCalls := 0
	ctx := WithPreWireCheck(WithMandatoryArtistSearchDispatch(t.Context()), func(context.Context) error {
		preWireCalls++
		return nil
	})
	_, first := p.SearchArtists(ctx, "apply cooldown", 0, 1)
	_, second := p.SearchArtists(ctx, "defer", 0, 1)
	var cooldown *LookupCooldownError
	if !errors.Is(first, ErrTemporarilyUnavailable) || !errors.As(second, &cooldown) ||
		cooldown.Remaining != 120*time.Second || calls != 1 || preWireCalls != 1 || waiter.calls.Load() != 1 {
		t.Fatalf("first=%v second=%v sends=%d pre-wire=%d waiter=%d",
			first, second, calls, preWireCalls, waiter.calls.Load())
	}
	want := now.Add(120 * time.Second)
	if !MandatoryArtistSearchRetryAfter(first).Equal(want) || !MandatoryArtistSearchRetryAfter(second).Equal(want) {
		t.Fatalf("first retry-after=%v second retry-after=%v want=%v",
			MandatoryArtistSearchRetryAfter(first), MandatoryArtistSearchRetryAfter(second), want)
	}
}

func TestMandatoryArtistSearchPreWireRefusalFollowsAdmission(t *testing.T) {
	var sends atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		sends.Add(1)
	}))
	defer server.Close()
	waiter := blockedPreWireWaiter{entered: make(chan struct{}), release: make(chan struct{})}
	native := server.Client().Transport.(*http.Transport).Clone()
	var dials atomic.Int32
	native.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		dials.Add(1)
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, server.Listener.Addr().String())
	}
	p, err := NewProvider(ProviderOptions{
		BaseURL:    "http://musicbrainz.org",
		PublicGate: NewPublicRateGateWithWaiter(waiter, nil),
		HTTPClient: &http.Client{Transport: native},
	})
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("request is no longer current")
	var checked atomic.Bool
	ctx := WithPreWireCheck(WithMandatoryArtistSearchDispatch(t.Context()), func(context.Context) error {
		checked.Store(true)
		return refused
	})
	done := make(chan error, 1)
	go func() {
		_, err := p.SearchArtists(ctx, "mandatory", 0, 1)
		done <- err
	}()
	select {
	case <-waiter.entered:
	case err := <-done:
		t.Fatalf("returned before admission: %v", err)
	}
	early := checked.Load() || dials.Load() != 0
	close(waiter.release)
	if err := <-done; !errors.Is(err, refused) || early || !checked.Load() || dials.Load() != 0 || sends.Load() != 0 {
		t.Fatalf("err=%v early=%t checked=%t dials=%d sends=%d",
			err, early, checked.Load(), dials.Load(), sends.Load())
	}
}

func TestOtherRoutesReturnRateLimitBeforeIndependentRequest(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	for _, route := range []string{"interactive", "release", "recording", "browse", "lookup"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if sends.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				body := emptyArtistSearchPage
				switch route {
				case "release", "recording":
					body = strings.ReplaceAll(body, "artists", route+"s")
				case "browse":
					body = `{"release-count":0,"release-offset":0,"releases":[]}`
				case "lookup":
					body = `{"id":"` + id + `","name":"Artist","sort-name":"Artist"}`
				}
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			p, err := NewProvider(ProviderOptions{BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			ctx := WithMandatoryArtistSearchDispatch(t.Context())
			for call := 1; call <= 2; call++ {
				switch route {
				case "interactive":
					_, err = p.SearchArtists(WithDurableLookupRetries(t.Context()), "artist", 0, 1)
				case "release":
					_, err = p.SearchReleases(ctx, "artist", 0, 1)
				case "recording":
					_, err = p.SearchRecordings(ctx, "artist", 0, 1)
				case "browse":
					_, err = p.BrowseReleasesByArtist(ctx, id, 0, 1)
				case "lookup":
					_, err = p.LookupArtist(ctx, id)
				}
				if call == 1 && (sends.Load() != 1 || !errors.Is(err, ErrTemporarilyUnavailable) || RetryableTransportFailure(err)) {
					t.Fatalf("first request sends=%d err=%v", sends.Load(), err)
				}
			}
			if err != nil || sends.Load() != 2 {
				t.Fatalf("sends=%d (want 2), err=%v", sends.Load(), err)
			}
		})
	}
}
