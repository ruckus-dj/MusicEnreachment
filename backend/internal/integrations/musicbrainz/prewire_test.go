package musicbrainz

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	if !checked.Load() || wire.Load() || collector.unavailable != nil {
		t.Fatal("pre-wire refusal reached network or recorded an outage")
	}
	if err := safeProviderError(ctx, errors.New("wrapped")); !errors.Is(err, skip) {
		t.Fatalf("provider error lost pre-wire sentinel: %v", err)
	}
}

type timedBody struct {
	io.Reader
	readAt time.Time
}

func (b *timedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.readAt = time.Now()
	return n, err
}

func TestDirectLookupWireDurationExcludesPreWireAndIncludesBody(t *testing.T) {
	collector := &responseCollector{directLookup: true}
	body := &timedBody{Reader: strings.NewReader("response")}
	var checkedAt time.Time
	transport := &governedTransport{base: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(body)}, nil
	})}
	ctx := context.WithValue(t.Context(), requestCollectorKey{}, collector)
	ctx = WithPreWireCheck(ctx, func(context.Context) error {
		checkedAt = time.Now()
		return nil
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if collector.wireStarted.Before(checkedAt) || collector.wireStarted.IsZero() {
		t.Fatal("wire timing started before the pre-wire check completed")
	}
	if body.readAt.IsZero() || collector.wireStarted.Add(collector.wireDuration).Before(body.readAt) {
		t.Fatal("wire timing did not include the bounded response read")
	}
}
