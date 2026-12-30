package musicbrainz

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

type blockedPreWireWaiter struct {
	entered chan struct{}
	release chan struct{}
}

type preWireNetworkError struct{}

func (*preWireNetworkError) Error() string   { return "pre-wire check failed" }
func (*preWireNetworkError) Timeout() bool   { return true }
func (*preWireNetworkError) Temporary() bool { return true }

func (w blockedPreWireWaiter) Wait(ctx context.Context) error {
	close(w.entered)
	select {
	case <-w.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestPreWireCheckRunsAfterPublicAdmission(t *testing.T) {
	logs := captureExchangeLogs(t)
	waiter := blockedPreWireWaiter{entered: make(chan struct{}), release: make(chan struct{})}
	gate := NewPublicRateGateWithWaiter(waiter, nil)
	var wire, checked atomic.Bool
	transport := &governedTransport{gate: gate, base: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
		wire.Store(true)
		return nil, errors.New("unexpected request")
	})}
	skip := &preWireNetworkError{}
	collector := &responseCollector{}
	ctx := context.WithValue(t.Context(), requestCollectorKey{}, collector)
	ctx = WithPreWireCheck(ctx, func(context.Context) error {
		checked.Store(true)
		return skip
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://musicbrainz.org/ws/2/release/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := transport.RoundTrip(request)
		done <- err
	}()
	<-waiter.entered
	if checked.Load() || wire.Load() {
		t.Fatal("request passed admission before waiter released")
	}
	close(waiter.release)
	if err := <-done; !errors.Is(err, skip) {
		t.Fatalf("pre-wire error = %v", err)
	}
	if !checked.Load() || wire.Load() || collector.unavailable != nil {
		t.Fatal("pre-wire refusal reached network or recorded an outage")
	}
	if err := safeProviderError(ctx); !errors.Is(err, skip) {
		t.Fatalf("provider error lost pre-wire sentinel: %v", err)
	}
	event := readExchangeLogs(t, logs, 1)[0]
	requireExchangeFields(t, event, map[string]any{"reason": "not_dispatched", "transport_entered": false, "wrote_request_trace": "unknown"}, "stage", "status", "wire_duration_us", "body_read_us",
		"wrote_request_us", "first_response_header_byte_us", "connection_reused", "dns_us", "connect_us", "tls_us")
	if event["rate_admission_us"] == nil {
		t.Fatal("pre-wire denial omitted an observed rate admission")
	}
}

func TestBackgroundPreWireChecks(t *testing.T) {
	busy := errors.New("foreground work pending")
	denied := errors.New("reservation refused")
	for _, tc := range []struct {
		name                string
		background, request error
		want                error
		order               string
	}{
		{"busy", busy, denied, busy, "B"},
		{"denied", nil, denied, denied, "BR"},
		{"allowed", nil, nil, nil, "BRW"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls string
			transport := preWireTransport{base: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
				calls += "W"
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})}
			ctx := t.Context()
			for attempt := range 2 {
				calls = ""
				ctx = WithBackgroundCheck(ctx, func(context.Context) error {
					calls += "B"
					return tc.background
				})
				ctx = WithPreWireCheck(ctx, func(context.Context) error {
					calls += "R"
					return tc.request
				})
				collector := &responseCollector{}
				req, err := http.NewRequestWithContext(context.WithValue(ctx, requestCollectorKey{}, collector),
					http.MethodGet, "https://example.invalid/", nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := transport.RoundTrip(req)
				if resp != nil {
					if closeErr := resp.Body.Close(); closeErr != nil {
						t.Fatal(closeErr)
					}
				}
				if calls != tc.order || !errors.Is(err, tc.want) || !errors.Is(collector.preWireError, tc.want) ||
					collector.dispatched != (tc.want == nil) || (resp != nil) != collector.dispatched {
					t.Fatalf("attempt %d: calls %q, err %v, recorded %v, dispatched %t", attempt, calls, err, collector.preWireError, collector.dispatched)
				}
			}
		})
	}
}
