package lrclib

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerthrottle"
)

type transportRoundTripFunc func(*http.Request) (*http.Response, error)

func (function transportRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func transportResponse(request *http.Request, status int, header http.Header, body io.ReadCloser) *http.Response {
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{StatusCode: status, Header: header, Body: body, Request: request}
}

func issueTransport(t *testing.T, transport http.RoundTripper, path string) chan error {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://lrclib.test"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		response, err := transport.RoundTrip(request)
		if err == nil {
			err = response.Body.Close()
		}
		done <- err
	}()
	return done
}

func TestPublicTransportSpacesStartsAtIdentifiedRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newPublicGate(providerthrottle.Options{})
		starts := make(chan time.Time, 2)
		transport := newPublicTransport(transportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			return transportResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
		}), gate)

		first := issueTransport(t, transport, "/first")
		firstStart := <-starts
		second := issueTransport(t, transport, "/second")
		secondStart := <-starts

		if spacing := secondStart.Sub(firstStart); spacing != PublicMinimumStartInterval {
			t.Fatalf("start spacing = %s, want exactly %s", spacing, PublicMinimumStartInterval)
		}
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if err := <-second; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPublicTransportWaitsAfterPreviousBodyCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const firstDuration = time.Second
		var calls atomic.Int32
		gate := newPublicGate(providerthrottle.Options{})
		starts := make(chan time.Time, 2)
		transport := newPublicTransport(transportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			if calls.Add(1) == 1 {
				time.Sleep(firstDuration)
			}
			return transportResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
		}), gate)

		first := issueTransport(t, transport, "/first")
		firstStart := <-starts
		second := issueTransport(t, transport, "/second")
		secondStart := <-starts

		want := firstDuration + PublicMinimumCompletionInterval
		if spacing := secondStart.Sub(firstStart); spacing != want {
			t.Fatalf("completion spacing = %s, want exactly %s", spacing, want)
		}
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if err := <-second; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPublicTransportHonorsRetryAfterWithJitter(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				gate := newPublicGate(providerthrottle.Options{
					Random: func() float64 { return 1 },
				})
				starts := make(chan time.Time, 2)
				transport := newPublicTransport(transportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
					starts <- time.Now()
					if calls.Add(1) == 1 {
						return transportResponse(request, status, http.Header{
							"Retry-After": []string{"10"},
						}, io.NopCloser(strings.NewReader(""))), nil
					}
					return transportResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
				}), gate)

				first := issueTransport(t, transport, "/first")
				<-starts
				if err := <-first; err != nil {
					t.Fatal(err)
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("throttled request was retried automatically: calls = %d", got)
				}
				completed := time.Now()

				second := issueTransport(t, transport, "/second")
				secondStart := <-starts
				want := 13 * time.Second
				if spacing := secondStart.Sub(completed); spacing != want {
					t.Fatalf("cooldown = %s, want exactly %s (Retry-After plus 30%% jitter)", spacing, want)
				}
				if err := <-second; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestPublicRateConstantsStayWithinDocumentedAllowance(t *testing.T) {
	if PublicMinimumStartInterval < time.Minute/PublicRequestsPerMinute {
		t.Fatalf("start interval %s allows more than %d starts per minute", PublicMinimumStartInterval, PublicRequestsPerMinute)
	}
	if PublicMinimumCompletionInterval < 200*time.Millisecond || PublicMinimumCompletionInterval > 500*time.Millisecond {
		t.Fatalf("completion interval %s is outside the documented 200-500ms range", PublicMinimumCompletionInterval)
	}
}

func TestPublicTransportAttemptTimeoutStartsAfterAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		admissionDelay := PublicRequestTimeout + time.Second
		gate := providerthrottle.NewLimiter(providerthrottle.Options{
			Concurrency: 1, StartInterval: admissionDelay,
		})
		var calls atomic.Int32
		transport := newPublicTransport(transportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls.Add(1)
			return transportResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(completeAbsentTrack))), nil
		}), gate)
		client, err := NewClientWithEndpoint(&http.Client{Transport: transport}, "https://lrclib.test")
		if err != nil {
			t.Fatal(err)
		}

		started := time.Now()
		if _, err := client.Lookup(context.Background(), Metadata{}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Lookup(context.Background(), Metadata{}); err != nil {
			t.Fatalf("admission wait was treated as an attempt timeout: %v", err)
		}
		if elapsed := time.Since(started); elapsed != admissionDelay {
			t.Fatalf("two attempts took %s, want exactly %s", elapsed, admissionDelay)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("base calls = %d, want 2", got)
		}
	})
}

func TestPublicTransportBoundsDispatchAfterAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := providerthrottle.NewLimiter(providerthrottle.Options{Concurrency: 1})
		transport := newPublicTransport(transportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}), gate)
		client, err := NewClientWithEndpoint(&http.Client{Transport: transport}, "https://lrclib.test")
		if err != nil {
			t.Fatal(err)
		}

		started := time.Now()
		_, err = client.Lookup(context.Background(), Metadata{})
		if err == nil || err.Error() != "lrclib request failed" {
			t.Fatalf("timeout error = %v, want the existing generic request failure", err)
		}
		if elapsed := time.Since(started); elapsed != PublicRequestTimeout {
			t.Fatalf("attempt took %s, want exactly %s", elapsed, PublicRequestTimeout)
		}
	})
}

type contextBlockingBody struct{ ctx context.Context }

func (body contextBlockingBody) Read([]byte) (int, error) {
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}

func (contextBlockingBody) Close() error { return nil }

func TestPublicTransportBoundsBodyReadAfterHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := providerthrottle.NewLimiter(providerthrottle.Options{Concurrency: 1})
		transport := newPublicTransport(transportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			return transportResponse(request, http.StatusOK, nil, contextBlockingBody{ctx: request.Context()}), nil
		}), gate)
		client, err := NewClientWithEndpoint(&http.Client{Transport: transport}, "https://lrclib.test")
		if err != nil {
			t.Fatal(err)
		}

		started := time.Now()
		_, err = client.Lookup(context.Background(), Metadata{})
		if err == nil || err.Error() != "invalid lrclib response" {
			t.Fatalf("body timeout error = %v, want the existing generic response failure", err)
		}
		if elapsed := time.Since(started); elapsed != PublicRequestTimeout {
			t.Fatalf("body read took %s, want exactly %s", elapsed, PublicRequestTimeout)
		}
	})
}

func TestPublicTransportPreservesCallerDeadlineDuringAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := providerthrottle.NewLimiter(providerthrottle.Options{Concurrency: 1})
		transport := newPublicTransport(transportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}), gate)
		client, err := NewClientWithEndpoint(&http.Client{Transport: transport}, "https://lrclib.test")
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, err := client.Lookup(ctx, Metadata{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("caller timeout error = %v, want context.DeadlineExceeded", err)
		}
	})
}
