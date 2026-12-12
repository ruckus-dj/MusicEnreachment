package providerthrottle

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func testResponse(request *http.Request, status int, header http.Header, body io.ReadCloser) *http.Response {
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{StatusCode: status, Header: header, Body: body, Request: request}
}

func issue(t *testing.T, transport http.RoundTripper, ctx context.Context, path string) chan error {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://provider.example"+path, nil)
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

func TestLimiterSpacesRequestStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		limiter := NewLimiter(Options{Concurrency: 1, StartInterval: interval})
		starts := make(chan time.Time, 3)
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			return testResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
		})
		transport := limiter.Transport(base)

		first := issue(t, transport, context.Background(), "/first")
		firstStart := <-starts
		second := issue(t, transport, context.Background(), "/second")
		secondStart := <-starts

		if spacing := secondStart.Sub(firstStart); spacing != interval {
			t.Fatalf("start spacing = %s, want exactly %s", spacing, interval)
		}
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if err := <-second; err != nil {
			t.Fatal(err)
		}
	})
}

func TestLimiterSpacesFromPreviousBodyCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			startInterval      = 50 * time.Millisecond
			completionInterval = 100 * time.Millisecond
			firstDuration      = 200 * time.Millisecond
		)
		var calls atomic.Int32
		limiter := NewLimiter(Options{
			Concurrency: 1, StartInterval: startInterval, CompletionInterval: completionInterval,
		})
		starts := make(chan time.Time, 3)
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			if calls.Add(1) == 1 {
				time.Sleep(firstDuration)
			}
			return testResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
		})
		transport := limiter.Transport(base)

		first := issue(t, transport, context.Background(), "/first")
		firstStart := <-starts
		second := issue(t, transport, context.Background(), "/second")
		secondStart := <-starts

		want := firstDuration + completionInterval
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

func TestLimiterHonorsRetryAfterWithJitter(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		fraction float64
		want     time.Duration
	}{
		{name: "429 no jitter", status: http.StatusTooManyRequests, fraction: 0, want: 10 * time.Second},
		{name: "429 maximum jitter", status: http.StatusTooManyRequests, fraction: 1, want: 13 * time.Second},
		{name: "503 maximum jitter", status: http.StatusServiceUnavailable, fraction: 1, want: 13 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				limiter := NewLimiter(Options{
					Concurrency:        1,
					RetryAfterStatuses: []int{http.StatusTooManyRequests, http.StatusServiceUnavailable},
					RetryAfterJitter:   0.3,
					Random:             func() float64 { return test.fraction },
				})
				starts := make(chan time.Time, 2)
				base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
					starts <- time.Now()
					if calls.Add(1) == 1 {
						return testResponse(request, test.status, http.Header{
							"Retry-After": []string{"10"},
						}, io.NopCloser(strings.NewReader(""))), nil
					}
					return testResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
				})
				transport := limiter.Transport(base)

				first := issue(t, transport, context.Background(), "/first")
				firstStart := <-starts
				if err := <-first; err != nil {
					t.Fatal(err)
				}
				completed := time.Now()

				second := issue(t, transport, context.Background(), "/second")
				secondStart := <-starts
				if spacing := secondStart.Sub(completed); spacing != test.want {
					t.Fatalf("cooldown = %s, want exactly %s", spacing, test.want)
				}
				if spacing := secondStart.Sub(firstStart); spacing < test.want {
					t.Fatalf("second start %s after first, want at least %s", spacing, test.want)
				}
				if err := <-second; err != nil {
					t.Fatal(err)
				}
				if got := calls.Load(); got != 2 {
					t.Fatalf("base calls = %d, want no automatic retry", got)
				}
			})
		})
	}
}

func TestLimiterProgressiveBackoffWithoutRetryAfterHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		limiter := NewLimiter(Options{
			Concurrency:        1,
			ProgressiveStatus:  http.StatusTooManyRequests,
			ProgressiveInitial: time.Second,
			ProgressiveMax:     time.Minute,
		})
		starts := make(chan time.Time, 4)
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			calls.Add(1)
			return testResponse(request, http.StatusTooManyRequests, nil, io.NopCloser(strings.NewReader(""))), nil
		})
		transport := limiter.Transport(base)

		var previous time.Time
		for index, want := range []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second} {
			done := issue(t, transport, context.Background(), "/request")
			start := <-starts
			if index > 0 {
				if spacing := start.Sub(previous); spacing != want {
					t.Fatalf("429 number %d started %s after the previous request, want %s", index+1, spacing, want)
				}
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			previous = start
		}
		if got := calls.Load(); got != 4 {
			t.Fatalf("base calls = %d, want 4", got)
		}
	})
}

func TestLimiterProgressiveBackoffResetsAfterNonThrottledResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statuses := []int{
			http.StatusTooManyRequests,
			http.StatusOK,
			http.StatusTooManyRequests,
			http.StatusTooManyRequests,
		}
		var calls atomic.Int32
		limiter := NewLimiter(Options{
			Concurrency:        1,
			ProgressiveStatus:  http.StatusTooManyRequests,
			ProgressiveInitial: time.Second,
			ProgressiveMax:     time.Minute,
		})
		starts := make(chan time.Time, 4)
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			index := int(calls.Add(1)) - 1
			starts <- time.Now()
			return testResponse(request, statuses[index], nil, io.NopCloser(strings.NewReader(""))), nil
		})
		transport := limiter.Transport(base)

		done := issue(t, transport, context.Background(), "/first")
		firstStart := <-starts
		if err := <-done; err != nil {
			t.Fatal(err)
		}

		done = issue(t, transport, context.Background(), "/second")
		secondStart := <-starts
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if spacing := secondStart.Sub(firstStart); spacing != time.Second {
			t.Fatalf("first 429 cooldown = %s, want 1s", spacing)
		}

		done = issue(t, transport, context.Background(), "/third")
		thirdStart := <-starts
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if spacing := thirdStart.Sub(secondStart); spacing != 0 {
			t.Fatalf("request after a successful response = %s, want no cooldown", spacing)
		}

		done = issue(t, transport, context.Background(), "/fourth")
		fourthStart := <-starts
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if spacing := fourthStart.Sub(thirdStart); spacing != time.Second {
			t.Fatalf("backoff after success = %s, want reset to 1s", spacing)
		}
	})
}

type trackingBody struct {
	mu     sync.Mutex
	closed bool
}

func (body *trackingBody) Read([]byte) (int, error) { return 0, io.EOF }

func (body *trackingBody) Close() error {
	body.mu.Lock()
	body.closed = true
	body.mu.Unlock()
	return nil
}

func (body *trackingBody) wasClosed() bool {
	body.mu.Lock()
	defer body.mu.Unlock()
	return body.closed
}

func TestLimiterCanceledWaitDoesNotReserveStartOrReachBase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		var calls atomic.Int32
		limiter := NewLimiter(Options{Concurrency: 1, StartInterval: interval})
		starts := make(chan time.Time, 3)
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls.Add(1)
			starts <- time.Now()
			return testResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
		})
		transport := limiter.Transport(base)

		first := issue(t, transport, context.Background(), "/first")
		firstStart := <-starts
		if err := <-first; err != nil {
			t.Fatal(err)
		}

		body := new(trackingBody)
		ctx, cancel := context.WithCancel(context.Background())
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://provider.example/canceled", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Body = body
		canceled := make(chan error, 1)
		go func() {
			_, err := transport.RoundTrip(request)
			canceled <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled wait error = %v, want context.Canceled", err)
		}
		if !body.wasClosed() {
			t.Fatal("canceled wait did not close the request body")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("canceled wait reached the base transport: calls = %d", got)
		}

		third := issue(t, transport, context.Background(), "/third")
		thirdStart := <-starts
		if err := <-third; err != nil {
			t.Fatal(err)
		}
		if spacing := thirdStart.Sub(firstStart); spacing != interval {
			t.Fatalf("canceled wait reserved a start slot: spacing = %s, want %s", spacing, interval)
		}
	})
}

type closeTrackingReadCloser struct {
	io.Reader
	closed bool
}

func (body *closeTrackingReadCloser) Close() error {
	body.closed = true
	return nil
}

func TestLimiterPreservesResponseBodyAndClose(t *testing.T) {
	limiter := NewLimiter(Options{Concurrency: 1})
	body := &closeTrackingReadCloser{Reader: strings.NewReader("provider body")}
	transport := limiter.Transport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return testResponse(request, http.StatusOK, nil, body), nil
	}))

	request, err := http.NewRequest(http.MethodGet, "https://provider.example/body", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "provider body" {
		t.Fatalf("body = %q", content)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if !body.closed {
		t.Fatal("underlying response body was not closed")
	}
}

func TestParseRetryAfterRejectsInvalidAndOverflowingValues(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if delay, ok := parseRetryAfter("17", now); !ok || delay != 17*time.Second {
		t.Fatalf("delta seconds = %s, %t", delay, ok)
	}
	if delay, ok := parseRetryAfter("0", now); !ok || delay != 0 {
		t.Fatalf("zero = %s, %t", delay, ok)
	}
	if delay, ok := parseRetryAfter(now.Add(5*time.Second).Format(http.TimeFormat), now); !ok || delay != 5*time.Second {
		t.Fatalf("HTTP date = %s, %t", delay, ok)
	}
	for _, value := range []string{"", "invalid", "-1", "9223372037", "9223372036854775808"} {
		if delay, ok := parseRetryAfter(value, now); ok {
			t.Fatalf("parseRetryAfter(%q) = %s, true; want ignored", value, delay)
		}
	}
}

func TestLimiterMarksProviderRequestOnlyAfterAdmission(t *testing.T) {
	delivery := provideractivity.Delivery{OperationID: uuid.New(), RiverJobID: 9, Attempt: 1}
	provideractivity.MarkStageForDelivery(delivery, provideractivity.StageReadingCache)
	defer provideractivity.ClearDelivery(delivery)
	ctx := provideractivity.WithDelivery(context.Background(), delivery)
	base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if stage, ok := provideractivity.CurrentStage(delivery); !ok || stage != provideractivity.StageHTTPRequest {
			t.Fatalf("stage at underlying request = %q, %v", stage, ok)
		}
		return testResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
	})
	if err := <-issue(t, NewLimiter(Options{Concurrency: 1}).Transport(base), ctx, "/admitted"); err != nil {
		t.Fatal(err)
	}
}

func TestLimiterSeparatesPacingWaitFromHTTP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		finish := make(chan struct{})
		limiter := NewLimiter(Options{Concurrency: 1, StartInterval: time.Minute})
		transport := limiter.Transport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/second" {
				close(started)
				<-finish
			}
			return testResponse(request, http.StatusOK, nil, http.NoBody), nil
		}))
		if err := <-issue(t, transport, t.Context(), "/first"); err != nil {
			t.Fatal(err)
		}
		delivery := provideractivity.JobDelivery(42, 1, time.Now())
		provideractivity.MarkStageForDelivery(delivery, "")
		defer provideractivity.ClearDelivery(delivery)
		ctx := provideractivity.WithDelivery(t.Context(), delivery)
		second := issue(t, transport, ctx, "/second")
		synctest.Wait()
		if stage, _ := provideractivity.CurrentStage(delivery); stage != provideractivity.StageWaitingRateLimit {
			t.Errorf("while pacing, provider stage = %q", stage)
		}
		<-started
		if stage, _ := provideractivity.CurrentStage(delivery); stage != provideractivity.StageHTTPRequest {
			t.Errorf("once dispatched, provider stage = %q", stage)
		}
		close(finish)
		if err := <-second; err != nil {
			t.Fatal(err)
		}
		if stage, _ := provideractivity.CurrentStage(delivery); stage != provideractivity.StageProcessingResponse {
			t.Fatalf("after closing response body, provider stage = %q", stage)
		}
	})
}
