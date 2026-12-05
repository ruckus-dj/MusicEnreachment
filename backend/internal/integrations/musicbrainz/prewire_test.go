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
	if !checked.Load() || wire.Load() || collector.wasUnavailable() {
		t.Fatal("pre-wire refusal reached network or recorded an outage")
	}
	if err := safeProviderError(ctx, errors.New("wrapped")); !errors.Is(err, skip) {
		t.Fatalf("provider error lost pre-wire sentinel: %v", err)
	}
}
