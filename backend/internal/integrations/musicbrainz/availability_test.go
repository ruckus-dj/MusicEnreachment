package musicbrainz

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestDurableRecordingLookupDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mbid = "6a097417-63d6-4bdb-b52c-0f559c53c6b8"
		const secret = "untrusted upstream diagnostic"
		calls := 0
		provider, err := NewProvider(ProviderOptions{
			BaseURL: "https://provider.invalid",
			HTTPClient: &http.Client{
				Timeout: time.Second,
				Transport: musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					calls++
					// A regression that re-arms http.Client.Timeout would shorten
					// the request context below the adapter deadline, so the
					// lookup would finish before RequestTimeout and fail the
					// duration assertion below.
					<-req.Context().Done()
					return nil, fmt.Errorf("%s: %w", secret, context.Cause(req.Context()))
				}),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = provider.LookupRecording(WithDurableLookupRetries(t.Context()), mbid)
		if !errors.Is(err, ErrTemporarilyUnavailable) || !strings.Contains(UnavailableReason(err), "timed out") {
			t.Fatalf("dispatched deadline lost its timeout classification: %v", err)
		}
		if calls != 1 || time.Since(start) != RequestTimeout || strings.Contains(err.Error(), secret) ||
			strings.Contains(err.Error(), "provider.invalid") {
			t.Fatalf("unexpected lookup outcome: calls=%d duration=%s err=%v", calls, time.Since(start), err)
		}
		if provider.httpClient.Timeout != 0 {
			t.Fatal("provider must not arm a competing HTTP client timeout")
		}
	})
}

func TestDurableRecordingLookupAdmissionDoesNotConsumeWireDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mbid = "6a097417-63d6-4bdb-b52c-0f559c53c6b8"
		const admissionDelay = 45 * time.Second
		provider, err := NewProvider(ProviderOptions{
			BaseURL: "https://provider.invalid",
			HTTPClient: &http.Client{Transport: musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, context.Cause(req.Context())
			})},
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx := WithPreWireCheck(WithDurableLookupRetries(t.Context()), func(context.Context) error {
			time.Sleep(admissionDelay)
			return nil
		})
		start := time.Now()
		_, err = provider.LookupRecording(ctx, mbid)
		code, _, _ := FailureDiagnostic(err)
		if code != "http_deadline" || time.Since(start) != admissionDelay+RequestTimeout {
			t.Fatalf("wire deadline = %s after admission, code=%q error=%v", time.Since(start)-admissionDelay, code, err)
		}
	})
}

func TestDurableRecordingLookupAdmissionDeadline(t *testing.T) {
	const mbid = "6a097417-63d6-4bdb-b52c-0f559c53c6b8"
	refused := errors.New("pre-wire refusal")
	for _, tt := range []struct {
		name        string
		publicWait  bool
		parentLimit bool
		check       func(context.Context) error
		want        error
	}{
		{name: "public gate", publicWait: true, want: ErrLookupAdmissionTimeout},
		{name: "pre-wire check interrupted", check: func(ctx context.Context) error {
			<-ctx.Done()
			return fmt.Errorf("untrusted admission diagnostic: %w", ctx.Err())
		}, want: ErrLookupAdmissionTimeout},
		{name: "pre-wire check completed too late", check: func(ctx context.Context) error {
			<-ctx.Done()
			return nil
		}, want: ErrLookupAdmissionTimeout},
		{name: "pre-wire refusal is not retryable", check: func(ctx context.Context) error {
			<-ctx.Done()
			return refused
		}, want: refused},
		{name: "parent deadline at public gate", publicWait: true, parentLimit: true, want: context.DeadlineExceeded},
		{name: "parent deadline in pre-wire check", parentLimit: true, check: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}, want: context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := WithDurableLookupRetries(t.Context())
				var gate *PublicRateGate
				if tt.publicWait {
					gate = NewPublicRateGateWithWaiter(
						blockedPreWireWaiter{entered: make(chan struct{})}, nil)
				}
				if tt.check != nil {
					ctx = WithPreWireCheck(ctx, tt.check)
				}
				if tt.parentLimit {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, RequestTimeout/2)
					defer cancel()
				}
				provider, err := NewProvider(ProviderOptions{
					PublicGate: gate,
					HTTPClient: &http.Client{Transport: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
						t.Error("admission failure dispatched a request")
						return nil, errors.New("unexpected dispatch")
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = provider.LookupRecording(ctx, mbid)
				if !errors.Is(err, tt.want) || UnavailableReason(err) != "" ||
					strings.Contains(err.Error(), "untrusted admission diagnostic") {
					t.Fatalf("admission error = %v; want %v without an outage report", err, tt.want)
				}
			})
		})
	}
}

func TestLookupAvailabilityDiagnostics(t *testing.T) {
	const secret = "untrusted upstream diagnostic"
	const mbid = "6a097417-63d6-4bdb-b52c-0f559c53c6b8"
	timeout := fmt.Errorf("%s: %w", secret, context.DeadlineExceeded)
	for _, tt := range []struct {
		name        string
		status      int
		transport   error
		bodyRead    error
		diagnostic  string
		notFound    bool
		nonDurable  bool
		cancelOuter bool
	}{
		{name: "transport timeout", transport: timeout, diagnostic: "timed out"},
		{name: "body timeout", status: 200, bodyRead: timeout, diagnostic: "timed out"},
		{name: "connection reset", transport: fmt.Errorf("%s: %w", secret, syscall.ECONNRESET), diagnostic: "Could not connect"},
		{name: "rate limited", status: 429, diagnostic: "HTTP 429"},
		{name: "server error", status: 502, diagnostic: "HTTP 502"},
		{name: "not implemented is terminal for durable lookup", status: http.StatusNotImplemented},
		{name: "not implemented is terminal for non-durable lookup", status: http.StatusNotImplemented, nonDurable: true},
		{name: "unclassified 5xx is terminal for durable lookup", status: http.StatusInsufficientStorage},
		{name: "not found", status: 404, notFound: true},
		{name: "not found with a slow body", status: 404, bodyRead: timeout},
		{name: "bad request", status: 400},
		{name: "invalid payload", status: 200},
		{name: "body integrity", status: 200, bodyRead: io.ErrUnexpectedEOF},
		{name: "unknown transport error", transport: errors.New(secret)},
		{name: "outer cancellation is not an outage", transport: timeout, cancelOuter: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if !tt.nonDurable {
				ctx = WithDurableLookupRetries(ctx)
			}
			requests := 0
			httpClient := &http.Client{Transport: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
				requests++
				if tt.cancelOuter {
					cancel()
				}
				if tt.transport != nil {
					return nil, tt.transport
				}
				var reader io.Reader = strings.NewReader(secret)
				if tt.bodyRead != nil {
					reader = failingLookupReader{err: tt.bodyRead}
				}
				return &http.Response{StatusCode: tt.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(reader)}, nil
			})}
			provider, err := NewProvider(ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: httpClient})
			if err != nil {
				t.Fatal(err)
			}
			_, err = provider.LookupRelease(ctx, mbid)
			if requests != 1 {
				t.Fatalf("lookup made %d wire requests; want exactly one", requests)
			}
			if err == nil || strings.Contains(err.Error(), secret) ||
				errors.Is(err, ErrEntityNotFound) != tt.notFound ||
				errors.Is(err, context.Canceled) != tt.cancelOuter ||
				errors.Is(err, ErrTemporarilyUnavailable) != (tt.diagnostic != "") {
				t.Fatalf("unexpected error classification: %v", err)
			}
			if got := UnavailableReason(err); !strings.Contains(got, tt.diagnostic) || (got != "") != (tt.diagnostic != "") {
				t.Fatalf("unavailable diagnostic = %q; want %q", got, tt.diagnostic)
			}
		})
	}
}

func TestDurableLookupPreservesPublicCooldown(t *testing.T) {
	now := time.Now()
	gate := NewPublicRateGateWithWaiter(nil, func() time.Time { return now })
	calls := 0
	client := &http.Client{Transport: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusTooManyRequests,
			Header: http.Header{"Retry-After": {"30"}},
			Body:   io.NopCloser(strings.NewReader("{}")),
		}, nil
	})}
	provider, err := NewProvider(ProviderOptions{PublicGate: gate, HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithDurableLookupRetries(t.Context())
	if _, err := provider.LookupRelease(ctx, "6a097417-63d6-4bdb-b52c-0f559c53c6b8"); !errors.Is(err, ErrTemporarilyUnavailable) {
		t.Fatalf("durable lookup error: %v", err)
	}
	gate.mu.Lock()
	cooldown := gate.cooldownUntil
	gate.mu.Unlock()
	if calls != 1 || !cooldown.Equal(now.Add(30*time.Second)) {
		t.Fatalf("calls=%d, cooldown=%s from now", calls, cooldown.Sub(now))
	}
	_, err = provider.LookupRelease(ctx, "6a097417-63d6-4bdb-b52c-0f559c53c6b8")
	var deferred *LookupCooldownError
	if !errors.As(err, &deferred) || deferred.Remaining != 30*time.Second || calls != 1 {
		t.Fatalf("cooling lookup should defer without dispatch: err=%v calls=%d", err, calls)
	}
}

func TestNonDurableRetryBackoff(t *testing.T) {
	for _, tt := range []struct {
		name        string
		status      int
		retryAfter  string
		deadline    time.Duration
		wantCalls   int
		wantElapsed time.Duration
	}{
		{name: "browse retry limit", status: 500, wantCalls: 6, wantElapsed: 5 * time.Second},
		{name: "lookup retry limit", status: 502, wantCalls: 6, wantElapsed: 5 * time.Second},
		{name: "retry after", status: 429, retryAfter: "2", wantCalls: 6, wantElapsed: 10 * time.Second},
		{name: "deadline interrupts wait", status: 503, retryAfter: "30", deadline: 3 * time.Second, wantCalls: 1, wantElapsed: 3 * time.Second},
		{name: "retry after cap", status: 503, retryAfter: "120", deadline: 61 * time.Second, wantCalls: 2, wantElapsed: 61 * time.Second},
		{name: "not implemented", status: 501, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				var start time.Time
				provider, err := NewProvider(ProviderOptions{
					BaseURL: "https://provider.invalid",
					HTTPClient: &http.Client{Transport: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
						if tt.status == 500 || tt.status == 502 {
							if elapsed := time.Since(start); elapsed != time.Duration(calls)*time.Second {
								t.Errorf("attempt %d at %s, want %ds", calls+1, elapsed, calls)
							}
						}
						calls++
						return &http.Response{StatusCode: tt.status, Header: http.Header{"Retry-After": {tt.retryAfter}},
							Body: io.NopCloser(strings.NewReader("untrusted upstream response"))}, nil
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx := t.Context()
				if tt.deadline != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.deadline)
					defer cancel()
				}
				start = time.Now()
				const mbid = "6a097417-63d6-4bdb-b52c-0f559c53c6b8"
				switch tt.status {
				case http.StatusInternalServerError:
					_, err = provider.BrowseReleasesByArtist(ctx, mbid, 100, 100)
				case http.StatusBadGateway:
					_, err = provider.LookupRecording(ctx, mbid)
				default:
					_, err = provider.SearchReleases(ctx, "test query", 0, 25)
				}
				if tt.deadline != 0 {
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("error = %v; want caller deadline", err)
					}
				} else if code, status, _ := FailureDiagnostic(err); code != "http_status" || status != tt.status {
					t.Fatalf("error = %v; want HTTP %d diagnostic", err, tt.status)
				}
				if elapsed := time.Since(start); calls != tt.wantCalls || elapsed != tt.wantElapsed {
					t.Fatalf("calls=%d, elapsed=%s; want %d, %s", calls, elapsed, tt.wantCalls, tt.wantElapsed)
				}
			})
		})
	}
}

type failingLookupReader struct{ err error }

func (r failingLookupReader) Read([]byte) (int, error) { return 0, r.err }
