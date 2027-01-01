package acoustid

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

type acoustidTransportRoundTripFunc func(*http.Request) (*http.Response, error)

func (function acoustidTransportRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func acoustidTransportResponse(request *http.Request, status int, header http.Header, body io.ReadCloser) *http.Response {
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{StatusCode: status, Header: header, Body: body, Request: request}
}

func issueAcoustidTransport(t *testing.T, transport http.RoundTripper, path string) chan error {
	t.Helper()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://acoustid.test"+path, nil)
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

func TestPublicTransportStartsNoMoreThanThreeTimesPerSecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newPublicGate(providerthrottle.Options{})
		starts := make(chan time.Time, 2)
		transport := newPublicTransport(acoustidTransportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			return acoustidTransportResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
		}), gate)

		first := issueAcoustidTransport(t, transport, "/first")
		firstStart := <-starts
		second := issueAcoustidTransport(t, transport, "/second")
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

func TestPublicTransportProgressiveBackoffWithoutRetryAfterHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		gate := newPublicGate(providerthrottle.Options{})
		starts := make(chan time.Time, 4)
		transport := newPublicTransport(acoustidTransportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			calls.Add(1)
			return acoustidTransportResponse(request, http.StatusTooManyRequests, nil, io.NopCloser(strings.NewReader(""))), nil
		}), gate)

		var previous time.Time
		for index, want := range []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second} {
			done := issueAcoustidTransport(t, transport, "/request")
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

func TestPublicTransportHonorsRetryAfterOn429(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		gate := newPublicGate(providerthrottle.Options{})
		starts := make(chan time.Time, 2)
		transport := newPublicTransport(acoustidTransportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			if calls.Add(1) == 1 {
				return acoustidTransportResponse(request, http.StatusTooManyRequests, http.Header{
					"Retry-After": []string{"5"},
				}, io.NopCloser(strings.NewReader(""))), nil
			}
			return acoustidTransportResponse(request, http.StatusOK, nil, io.NopCloser(strings.NewReader(""))), nil
		}), gate)

		first := issueAcoustidTransport(t, transport, "/first")
		<-starts
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("throttled request was retried automatically: calls = %d", got)
		}
		completed := time.Now()

		second := issueAcoustidTransport(t, transport, "/second")
		secondStart := <-starts
		if spacing := secondStart.Sub(completed); spacing != 5*time.Second {
			t.Fatalf("cooldown = %s, want the header's 5s", spacing)
		}
		if err := <-second; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPublicLookupWaitsThroughCooldownBeforeStartingItsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		base := acoustidTransportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls++
			deadline, ok := request.Context().Deadline()
			if !ok || time.Until(deadline) != RequestTimeout {
				t.Errorf("admitted request deadline = %v; want network timeout %s", deadline, RequestTimeout)
			}
			header := http.Header{"Content-Type": {"application/json"}}
			if calls == 1 {
				header.Set("Retry-After", "15")
				return acoustidTransportResponse(request, http.StatusTooManyRequests, header,
					io.NopCloser(strings.NewReader(`{"status":"error","error":{"code":14}}`))), nil
			}
			return acoustidTransportResponse(request, http.StatusOK, header,
				io.NopCloser(strings.NewReader(`{"status":"ok","results":[]}`))), nil
		})
		client := newPublicLookupClient("https://acoustid.test/lookup", newPublicTransport(base, newPublicGate(providerthrottle.Options{})))
		if err := client.VerifyKeys(t.Context(), applicationKey, userKey); ResponseCode(err) != 14 || calls != 1 {
			t.Fatalf("probe error = %v, calls = %d", err, calls)
		}
		start := time.Now()
		result, err := client.Lookup(t.Context(), applicationKey, userKey, fingerprint, 180)
		if err != nil || !result.Available || time.Since(start) != 15*time.Second || calls != 2 {
			t.Fatalf("later lookup = %+v, %v; elapsed=%s, network calls=%d", result, err, time.Since(start), calls)
		}
	})
}

func TestPublicRateConstantsNeverBurstAboveThreePerSecond(t *testing.T) {
	if PublicMinimumStartInterval*PublicRequestsPerSecond < time.Second {
		t.Fatalf("start interval %s allows more than %d starts per second", PublicMinimumStartInterval, PublicRequestsPerSecond)
	}
	if PublicMinimumStartInterval > time.Second/PublicRequestsPerSecond+time.Nanosecond {
		t.Fatalf("start interval %s is more conservative than one-third second rounded up", PublicMinimumStartInterval)
	}
}

func TestPublicAcoustIDChecksCredentialsAfterCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts []time.Time
		base := acoustidTransportRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts = append(starts, time.Now())
			headers := http.Header{"Content-Type": {"application/json"}}
			if len(starts) == 1 {
				headers.Set("Retry-After", "3")
				return acoustidTransportResponse(request, http.StatusTooManyRequests, headers, http.NoBody), nil
			}
			return acoustidTransportResponse(request, http.StatusOK, headers, io.NopCloser(strings.NewReader(`{"status":"ok","results":[]}`))), nil
		})
		transport := newPublicTransport(base, newPublicGate(providerthrottle.Options{}))
		lookup := newPublicLookupClient("https://acoustid.test/lookup", transport)
		probe := NewClientWithEndpoint(&http.Client{Transport: transport, Timeout: RequestTimeout}, nil, "https://acoustid.test/lookup")
		if err := probe.VerifyKeys(t.Context(), applicationKey, userKey); err == nil {
			t.Fatal("missing 429")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cancelled := WithCredentialCheck(ctx, func(ctx context.Context) (bool, error) {
			cancel()
			return false, ctx.Err()
		})
		if err := checkCredentials(cancelled); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled guard: %v", err)
		}
		expired := WithCredentialCheck(t.Context(), func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		})
		checks := 0
		stale := WithCredentialCheck(t.Context(), func(context.Context) (bool, error) {
			checks++
			return time.Since(starts[0]) < 3*time.Second, nil
		})
		if _, err := lookup.Lookup(stale, applicationKey, userKey, fingerprint, 180); !errors.Is(err, ErrCredentialsChanged) || checks != 1 || len(starts) != 1 {
			t.Fatal("lookup bypassed the post-cooldown revision check")
		}
		if err := probe.VerifyKeys(stale, applicationKey, userKey); !errors.Is(err, ErrCredentialsChanged) || checks != 2 || len(starts) != 1 {
			t.Fatal("probe sent a stale partner")
		}
		slow := WithCredentialCheck(t.Context(), func(context.Context) (bool, error) {
			time.Sleep(time.Second)
			return true, nil
		})
		if _, err := lookup.Lookup(slow, applicationKey, userKey, fingerprint, 180); err != nil {
			t.Fatal(err)
		}
		if err := probe.VerifyKeys(t.Context(), applicationKey, userKey); err != nil {
			t.Fatal(err)
		}
		if len(starts) != 3 || starts[2].Sub(starts[1]) < PublicMinimumStartInterval {
			t.Fatal("slow check broke public pacing")
		}
		if err := checkCredentials(expired); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired guard: %v", err)
		}
	})
}
