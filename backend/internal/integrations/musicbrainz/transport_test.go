package musicbrainz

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

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"golang.org/x/time/rate"
)

func TestPublicGateConcurrentWaitersRespectExtendedCooldownAndRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiterInterval := 10 * time.Millisecond
		waiter := rateWaiter{limiter: rate.NewLimiter(rate.Every(limiterInterval), 1)}
		gate := NewPublicRateGateWithWaiter(waiter, time.Now)
		gate.mu.Lock()
		gate.cooldownUntil = time.Now().Add(40 * time.Millisecond)
		gate.mu.Unlock()

		type arrival struct {
			at  time.Time
			err error
		}
		results := make(chan arrival, 3)
		for range 3 {
			go func() { err := gate.wait(context.Background()); results <- arrival{at: time.Now(), err: err} }()
		}
		synctest.Wait()
		time.Sleep(10 * time.Millisecond)
		gate.mu.Lock()
		extendedDeadline := time.Now().Add(80 * time.Millisecond)
		gate.cooldownUntil = extendedDeadline
		gate.mu.Unlock()
		arrivals := make([]time.Time, 0, 3)
		for range 3 {
			result := <-results
			if result.err != nil {
				t.Fatal(result.err)
			}
			arrivals = append(arrivals, result.at)
		}
		for i, at := range arrivals {
			if at.Before(extendedDeadline) {
				t.Fatalf("gate returned before extended cooldown: arrival %d at %s, deadline %s", i, at, extendedDeadline)
			}
			if i > 0 && at.Sub(arrivals[i-1]) < limiterInterval {
				t.Fatalf("concurrent waiters burst after cooldown: %v", arrivals)
			}
		}
	})
}

func TestRateWaiterCancellationDoesNotLeaveFutureReservation(t *testing.T) {
	limiter := rate.NewLimiter(rate.Every(time.Second), 1)
	waiter := rateWaiter{limiter: limiter}
	if err := waiter.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := waiter.Wait(ctx); err == nil {
		t.Fatal("expected canceled wait")
	}
	if tokens := limiter.Tokens(); tokens <= 0 {
		t.Fatalf("canceled future reservation was not restored: %v tokens remain", tokens)
	}
}

type countingRequestWaiter struct{ calls atomic.Int32 }

// Limit keeps the gate's completion-spacing floor fast in tests while still
// exercising the limitProvider path.
func (waiter *countingRequestWaiter) Limit() rate.Limit { return rate.Every(time.Millisecond) }

func (waiter *countingRequestWaiter) Wait(context.Context) error {
	waiter.calls.Add(1)
	return nil
}

type musicBrainzTestRoundTripper func(*http.Request) (*http.Response, error)

func (roundTripper musicBrainzTestRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTripper(request)
}

func TestConnectivityAndSDKProviderSharePublicRequestGate(t *testing.T) {
	waiter := new(countingRequestWaiter)
	gate := NewPublicRateGateWithWaiter(waiter, time.Now)
	var requestCount atomic.Int32
	transport := &governedTransport{
		gate: gate,
		base: musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			requestCount.Add(1)
			body := `{"id":"5b11f4ce-a62d-471e-81fc-a69a8278c7da"}`
			if strings.Contains(request.URL.Path, "/release/") {
				body = `{"count":0,"offset":0,"created":"2026-01-01T00:00:00Z","releases":[]}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)), Request: request,
			}, nil
		}),
	}
	sharedClient := &http.Client{Transport: transport, Timeout: RequestTimeout}
	checker := NewClientWithHTTPClient(sharedClient)
	if result := checker.CheckConnectivity(context.Background(), "public", ""); !result.Success {
		t.Fatalf("connectivity check failed: %s", result.Error)
	}
	provider, err := NewProvider(ProviderOptions{
		BaseURL: OfficialWebsite, PublicGate: gate, HTTPClient: sharedClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SearchReleases(context.Background(), "test", 0, 1); err != nil {
		t.Fatal(err)
	}
	if got := requestCount.Load(); got != 2 {
		t.Fatalf("HTTP requests = %d, want 2", got)
	}
	if got := waiter.calls.Load(); got != 2 {
		t.Fatalf("shared gate waits = %d, want one per checker/provider request", got)
	}
}

func TestPublicDispatchSerializationSpacing(t *testing.T) {
	gate := NewPublicRateGateWithWaiter(rate.NewLimiter(100, 1), time.Now)
	interval := gate.interval
	if interval <= 0 {
		t.Fatalf("gate interval = %s, want positive spacing", interval)
	}

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	var mu sync.Mutex
	var firstCompleted time.Time
	var secondEntered time.Time

	transport := &governedTransport{
		gate: gate,
		base: musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				close(firstEntered)
				<-releaseFirst
				mu.Lock()
				firstCompleted = time.Now()
				mu.Unlock()
			} else {
				mu.Lock()
				secondEntered = time.Now()
				mu.Unlock()
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
				Request:    request,
			}, nil
		}),
	}
	client := &http.Client{Transport: transport, Timeout: RequestTimeout}

	dispatch := func(path string) chan error {
		done := make(chan error, 1)
		go func() {
			request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://musicbrainz.org/ws/2/"+path, nil)
			if err != nil {
				done <- err
				return
			}
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
			}
			done <- err
		}()
		return done
	}

	first := dispatch("artist/first")
	<-firstEntered
	second := dispatch("artist/second")
	// Let the second caller reach the dispatch permit while the first is still
	// in flight. It must not enter the base transport before the first finishes.
	time.Sleep(10 * time.Millisecond)
	mu.Lock()
	queuedEntered := !secondEntered.IsZero()
	mu.Unlock()
	if queuedEntered {
		t.Fatal("second dispatch entered while the first was still in flight")
	}

	close(releaseFirst)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	completed := firstCompleted
	entered := secondEntered
	mu.Unlock()
	if spacing := entered.Sub(completed); spacing < interval {
		t.Fatalf("second dispatch spacing = %s, want >= %s from first completion", spacing, interval)
	}
}

func TestCanceledQueuedDispatchReleasesPermitWithoutHTTP(t *testing.T) {
	gate := NewPublicRateGateWithWaiter(rate.NewLimiter(1000, 1), time.Now)

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	transport := &governedTransport{
		gate: gate,
		base: musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				close(firstEntered)
				<-releaseFirst
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
				Request:    request,
			}, nil
		}),
	}
	client := &http.Client{Transport: transport, Timeout: RequestTimeout}

	do := func(ctx context.Context, path string) chan error {
		done := make(chan error, 1)
		go func() {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://musicbrainz.org/ws/2/"+path, nil)
			if err != nil {
				done <- err
				return
			}
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
			}
			done <- err
		}()
		return done
	}

	first := do(context.Background(), "artist/first")
	<-firstEntered

	ctx, cancel := context.WithCancel(context.Background())
	second := do(ctx, "artist/second")
	// Let the canceled caller queue behind the in-flight dispatch permit.
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-second; err == nil {
		t.Fatal("expected canceled queued dispatch to fail")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("canceled dispatch reached the base transport: calls = %d", got)
	}

	close(releaseFirst)
	if err := <-first; err != nil {
		t.Fatal(err)
	}

	third := do(context.Background(), "artist/third")
	if err := <-third; err != nil {
		t.Fatalf("dispatch permit was not released after cancellation: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("base transport calls = %d, want 2", got)
	}
}

type cooldownStoreFixture struct {
	deadlines   map[[32]byte]time.Time
	failWrite   bool
	expireFirst bool
	writes      int
}

func (s *cooldownStoreFixture) MusicBrainzServerCooldown(_ context.Context, key [32]byte) (time.Time, error) {
	return s.deadlines[key], nil
}

func (s *cooldownStoreFixture) ExtendMusicBrainzServerCooldown(ctx context.Context, key [32]byte, until time.Time) error {
	s.writes++
	if s.expireFirst && s.writes == 1 {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.failWrite {
		return errors.New("write unavailable")
	}
	if until.After(s.deadlines[key]) {
		s.deadlines[key] = until
	}
	return nil
}

func TestObservedRetryAfterCooldownBlocksNextDispatch(t *testing.T) {
	for _, format := range []string{"seconds", "HTTP-date", "repair synchronous write", "first write timeout", "429"} {
		t.Run(format, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				start := time.Now()
				until := start.Add(120 * time.Second)
				hint := "120"
				statusCode := 503
				if format == "429" {
					statusCode = 429
				}
				if format == "HTTP-date" {
					hint = until.UTC().Format(http.TimeFormat)
				}
				store := &cooldownStoreFixture{deadlines: make(map[[32]byte]time.Time), failWrite: format == "repair synchronous write"}
				store.expireFirst = format == "first write timeout"
				pool := providerpool.New(1, 0)
				var calls int
				newClient := func() *http.Client {
					client := NewCatalogHTTPClientWithCooldown(NewPublicRateGate(), pool, nil, store)
					client.Transport.(*governedTransport).base = musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
						calls++
						if calls == 1 {
							if req.URL.Query().Get("release") != browseReleaseID {
								t.Fatal("expected a recording browse")
							}
							return &http.Response{StatusCode: statusCode, Header: http.Header{"Retry-After": {hint}}, Body: http.NoBody}, nil
						}
						if !strings.HasSuffix(req.URL.Path, "/recording/"+browseTrackA) {
							t.Fatal("unexpected request during cooldown")
						}
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
							Body: io.NopCloser(strings.NewReader(`{"id":"` + browseTrackA + `","title":"Track","releases":[]}`))}, nil
					})
					return client
				}
				client := newClient()
				p, err := NewProvider(ProviderOptions{BaseURL: "https://Example.test:443/private", HTTPClient: client,
					BasicAuth: BasicAuth{Username: "test", Password: "secret"}})
				if err != nil {
					t.Fatal(err)
				}
				journal := &browseJournal{saved: make(map[string]DeliveryOutcome), attempts: make(map[string]int)}
				if _, err := p.LookupRecording(WithBackgroundDelivery(ctx), browseTrackA); !errors.Is(err, errMissingDelivery) || calls != 0 {
					t.Fatalf("unguarded background request: %v", err)
				}
				journal.blockUntil = until
				late := WithDelivery(WithRecordingProbe(ctx), journal, DeliveryOptions{})
				if _, err := p.LookupRecording(late, browseTrackA); !errors.Is(err, ErrDeliveryDeferred) ||
					!journal.at.Equal(until) || len(journal.attempts) != 0 || calls != 0 {
					t.Fatalf("cooldown during reservation: %v", err)
				}
				journal.blockUntil = time.Time{}
				browseCtx := ctx
				if !store.failWrite && !store.expireFirst {
					browseCtx = WithDelivery(ctx, journal, DeliveryOptions{})
				}
				_, err = p.BrowseRecordingsByRelease(browseCtx, browseReleaseID, []string{browseTrackA, browseTrackB})
				if _, status, _ := FailureDiagnostic(err); status != statusCode || calls != 1 || DeliveryDeferred(browseCtx) {
					t.Fatalf("browse calls=%d err=%v", calls, err)
				}
				key := serverDigest(mustRequest(t, "https://example.test/other").URL)
				if key == serverDigest(mustRequest(t, "http://example.test:443/").URL) ||
					key == serverDigest(mustRequest(t, "https://other.test/").URL) {
					t.Fatal("distinct origins share a cooldown")
				}
				if store.expireFirst && (store.writes != 2 || errors.Is(err, errCooldownWrite) || time.Since(start) != 2500*time.Millisecond) {
					t.Fatalf("second write after timeout: writes=%d elapsed=%v err=%v", store.writes, time.Since(start), err)
				}
				if !store.failWrite && !store.expireFirst && len(journal.saved) != 1 {
					t.Fatal("missing terminal browse outcome")
				}
				for _, out := range journal.saved {
					if out.ServerSHA256 != key || !out.RetryAfter.Equal(until) {
						t.Fatal("journal lacks the server deadline")
					}
				}
				if store.failWrite {
					if !errors.Is(err, errCooldownWrite) || store.writes != 2 {
						t.Fatalf("unreported persistence failure: %v", err)
					}
					store.failWrite = false
					if _, err := p.LookupRecording(ctx, browseTrackA); err == nil || calls != 1 || store.writes != 3 {
						t.Fatalf("unconfirmed deadline was not repaired: %v", err)
					}
				}
				if !store.deadlines[key].Equal(until) || len(store.deadlines) != 1 {
					t.Fatal("server deadline missing")
				}
				// Recreate the transport, gates and provider. Only the store survives.
				client = newClient()
				p, err = NewProvider(ProviderOptions{BaseURL: "https://example.test/other", HTTPClient: client})
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(119*time.Second - time.Since(start))
				if _, err := p.LookupRecording(ctx, browseTrackA); !MandatoryArtistSearchRetryAfter(err).Equal(until) {
					t.Fatalf("direct lookup bypassed cooldown: %v", err)
				}
				probe := WithDelivery(WithRecordingProbe(ctx), journal, DeliveryOptions{Scope: "other queue"})
				if _, err := p.LookupRecording(probe, browseTrackA); !errors.Is(err, ErrDeliveryDeferred) ||
					journal.pending.Attempt != 0 || !journal.at.Equal(until) {
					t.Fatalf("probe was not deferred without debit: %v", err)
				}
				if NewClientWithHTTPClient(client).CheckConnectivity(ctx, "self-hosted", "https://example.test").Success || calls != 1 {
					t.Fatal("connectivity bypassed cooldown")
				}
				if busy, _, waiting := pool.Usage(); busy != 0 || waiting != 0 || time.Since(start) != 119*time.Second {
					t.Fatal("cooldown waited or held a permit")
				}
				other, err := NewProvider(ProviderOptions{BaseURL: "https://example.test:444", HTTPClient: client})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := other.LookupRecording(ctx, browseTrackA); err != nil || calls != 2 {
					t.Fatalf("unrelated origin blocked: %v", err)
				}
				time.Sleep(time.Second)
				if _, err := p.LookupRecording(ctx, browseTrackA); err != nil || calls != 3 || time.Since(start) != 120*time.Second {
					t.Fatalf("independent direct request at expiry: calls=%d err=%v", calls, err)
				}
			})
		})
	}

	gate := NewPublicRateGateWithWaiter(rate.NewLimiter(1000, 1), time.Now)
	var calls atomic.Int32
	transport := &governedTransport{
		gate: gate,
		base: musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"1"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
				Request:    request,
			}, nil
		}),
	}
	client := &http.Client{Transport: transport, Timeout: RequestTimeout}

	first, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://musicbrainz.org/ws/2/artist/first", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(first)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()

	// observeRetryAfter runs inside the dispatch permit, so the cooldown must
	// already be recorded once the first round trip has completed.
	gate.mu.Lock()
	cooldown := gate.cooldownUntil
	gate.mu.Unlock()
	if !cooldown.After(time.Now()) {
		t.Fatal("Retry-After was not observed before the dispatch permit was released")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	second, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://musicbrainz.org/ws/2/artist/second", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(second); err == nil {
		t.Fatal("expected server-directed cooldown to block the next dispatch")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("cooldown did not block the next dispatch: base calls = %d", got)
	}
}

func TestPublicHostClassificationIgnoresCaseAndPort(t *testing.T) {
	for host, want := range map[string]bool{
		"MusicBrainz.org":               true,
		"MUSICBRAINZ.ORG:443":           true,
		"api.musicbrainz.org:443":       true,
		"notmusicbrainz.org":            false,
		"musicbrainz.org.attacker.test": false,
		"selfhost.test":                 false,
	} {
		request, err := http.NewRequest(http.MethodGet, "https://"+host+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := IsPublicHost(request.URL.Hostname()); got != want {
			t.Errorf("host %q classified as %t, want %t", host, got, want)
		}
	}
}

func TestSelfHostedRateWaitCancellationDoesNotHoldGate(t *testing.T) {
	gate := &selfHostedGate{limiter: rate.NewLimiter(rate.Every(40*time.Millisecond), 1)}
	if err := gate.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := gate.wait(ctx); err == nil {
		t.Fatal("expected canceled wait")
	}
	if err := gate.wait(context.Background()); err != nil {
		t.Fatalf("later call blocked after cancellation: %v", err)
	}
}

func TestSharedSelfHostedRateGateDoesNotDelayFirstRequestAndKeepsBudgetOnConfigure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := new(SelfHostedRateGate)
		gate.Configure(0.04)
		started := time.Now()
		if err := gate.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("first request was delayed: %s", elapsed)
		}
		// Runtime changes update the delay but must not reset the already reserved
		// next request slot.
		gate.Configure(0.02)
		started = time.Now()
		if err := gate.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed != 20*time.Millisecond {
			t.Fatalf("wait after configure = %s, want 20ms", elapsed)
		}

		gate.Configure(0)
		started = time.Now()
		if err := gate.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed != 0 {
			t.Fatalf("zero delay blocked: %s", elapsed)
		}
	})
}

func TestSharedSelfHostedRateGateWaitIsCancelable(t *testing.T) {
	gate := new(SelfHostedRateGate)
	gate.Configure(0.2)
	if err := gate.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := gate.Wait(ctx); err == nil {
		t.Fatal("expected canceled wait")
	}
	if time.Since(started) > 100*time.Millisecond {
		t.Fatal("canceled wait did not return promptly")
	}
}

func TestSharedSelfHostedRateGateCanceledWaitDoesNotReserveSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		gate := new(SelfHostedRateGate)
		gate.Configure(interval.Seconds())
		if err := gate.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		gate.mu.Lock()
		lastDispatch := gate.lastDispatch
		gate.mu.Unlock()

		for range 3 {
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() { result <- gate.Wait(ctx) }()
			synctest.Wait() // The waiter is durably blocked on the gate timer.
			cancel()
			if err := <-result; err != context.Canceled {
				t.Fatalf("canceled wait error = %v, want %v", err, context.Canceled)
			}
			gate.mu.Lock()
			got := gate.lastDispatch
			gate.mu.Unlock()
			if !got.Equal(lastDispatch) {
				t.Fatalf("canceled wait reserved a slot: last dispatch changed from %s to %s", lastDispatch, got)
			}
		}

		if err := gate.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		gate.mu.Lock()
		got := gate.lastDispatch
		gate.mu.Unlock()
		if want := lastDispatch.Add(interval); !got.Equal(want) {
			t.Fatalf("successful wait reserved at %s, want exactly one interval later at %s", got, want)
		}
	})
}

func TestProviderConstructionDoesNotReconfigureSharedSelfHostedGate(t *testing.T) {
	gate := new(SelfHostedRateGate)
	gate.Configure(0.02)
	if _, err := NewProvider(ProviderOptions{
		BaseURL: "https://musicbrainz.example", SelfHostedThrottle: true,
		SelfHostedDelaySeconds: 0.01, SelfHostedRateGate: gate,
	}); err != nil {
		t.Fatal(err)
	}
	gate.mu.Lock()
	interval := gate.interval
	gate.mu.Unlock()
	if interval != 20*time.Millisecond {
		t.Fatalf("provider construction changed shared interval to %s", interval)
	}
}

func governedTestDo(t *testing.T, client *http.Client, ctx context.Context, url string) chan error {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
		}
		done <- err
	}()
	return done
}

func TestSelfHostedPoolGatesOnlyNonPublicHosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waiter := new(countingRequestWaiter)
		gate := NewPublicRateGateWithWaiter(waiter, time.Now)
		pool := providerpool.New(SelfHostedHTTPLimit(32), 0)
		entered := make(chan string, 6)
		releaseSelfHosted := make(chan struct{})
		base := musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			entered <- request.URL.Host
			if request.URL.Host == "mb.example.test" {
				<-releaseSelfHosted
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
				Request:    request,
			}, nil
		})
		var requests []chan error
		for range 5 {
			client := &http.Client{
				Transport: &governedTransport{base: base, gate: gate, selfHostedPool: pool},
				Timeout:   RequestTimeout,
			}
			requests = append(requests, governedTestDo(t, client, t.Context(), "https://mb.example.test/ws/2/artist"))
		}
		checkUsage := func(wantBusy, wantLimit, wantWaiting int) {
			t.Helper()
			synctest.Wait()
			busy, limit, waiting := pool.Usage()
			if busy != wantBusy || limit != wantLimit || waiting != wantWaiting {
				t.Fatalf("shared pool busy/limit/waiting = %d/%d/%d, want %d/%d/%d", busy, limit, waiting, wantBusy, wantLimit, wantWaiting)
			}
		}
		checkUsage(4, 4, 1)
		for range 4 {
			if got := <-entered; got != "mb.example.test" {
				t.Fatalf("self-hosted host = %q", got)
			}
		}
		pool.SetLimit(SelfHostedHTTPLimit(2))
		checkUsage(4, 2, 1)
		for busy := 3; busy >= 2; busy-- {
			releaseSelfHosted <- struct{}{}
			checkUsage(busy, 2, 1)
		}

		client := &http.Client{Transport: &governedTransport{base: base, gate: gate, selfHostedPool: pool}}
		public := governedTestDo(t, client, context.Background(), "https://musicbrainz.org/ws/2/artist")
		synctest.Wait()
		select {
		case host := <-entered:
			if host != "musicbrainz.org" {
				t.Fatalf("public request host = %q", host)
			}
		default:
			t.Fatal("self-hosted pool blocked a public request")
		}

		releaseSelfHosted <- struct{}{}
		checkUsage(2, 2, 0)
		pool.SetLimit(SelfHostedHTTPLimit(8))
		checkUsage(2, 4, 0)
		close(releaseSelfHosted)
		for _, done := range append(requests, public) {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if got := waiter.calls.Load(); got != 1 {
			t.Fatalf("public gate waits = %d, want only the public request", got)
		}
	})
}

func TestCatalogHTTPClientKeepsClientSettings(t *testing.T) {
	gate := NewPublicRateGate()
	pool := providerpool.New(2, time.Second)
	client := NewCatalogHTTPClient(gate, pool, nil)
	transport, ok := client.Transport.(*governedTransport)
	if !ok {
		t.Fatalf("transport = %T, want *governedTransport", client.Transport)
	}
	if transport.gate != gate || transport.selfHostedPool != pool {
		t.Fatalf("transport gate or pool was not preserved: %#v", transport)
	}
	if client.Timeout != RequestTimeout {
		t.Fatalf("timeout = %s, want %s", client.Timeout, RequestTimeout)
	}

	withoutPool := NewCatalogHTTPClient(gate, nil, nil)
	plainTransport, ok := withoutPool.Transport.(*governedTransport)
	if !ok || plainTransport.selfHostedPool != nil || plainTransport.gate != gate {
		t.Fatalf("nil pool did not preserve the existing client behavior: %#v", plainTransport)
	}
}

func TestCatalogCheckBeforeWire(t *testing.T) {
	disabled := errors.New("disabled")
	for _, tc := range []struct {
		name, endpoint string
		throttle       bool
	}{
		{"public", OfficialWebsite, false},
		{"without-delay", "https://mb.example.test", false},
		{"with-delay", "https://mb.example.test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := tc.endpoint
			pool := providerpool.New(1, 0)
			gate := NewPublicRateGateWithWaiter(new(countingRequestWaiter), time.Now)
			var enabled bool
			client := NewCatalogHTTPClient(NewPublicRateGate(), pool, func(context.Context) error {
				if !enabled {
					return disabled
				}
				return nil
			})
			client.Transport.(*governedTransport).base = musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected network dispatch")
				return nil, nil
			})
			provider, err := NewProvider(ProviderOptions{BaseURL: endpoint, PublicGate: gate, HTTPClient: client, SelfHostedThrottle: tc.throttle})
			if err != nil {
				t.Fatal(err)
			}
			transport, ok := provider.httpClient.Transport.(*governedTransport)
			if !ok || transport.selfHostedPool != pool {
				t.Fatal("provider construction dropped the self-hosted pool")
			}
			reserved := errors.New("request check")
			ctx := WithPreWireCheck(t.Context(), func(context.Context) error { return reserved })
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []error{disabled, reserved} {
				if _, err := transport.RoundTrip(req.Clone(ctx)); !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
				enabled = true
			}
			ctx = WithPreWireCheck(t.Context(), func(context.Context) error {
				enabled = false
				return nil
			})
			if _, err := transport.RoundTrip(req.Clone(ctx)); enabled || !errors.Is(err, disabled) {
				t.Fatalf("disabled during request check: enabled=%t, err=%v", enabled, err)
			}
		})
	}
}

func TestSelfHostedThrottleWaitsAfterPoolAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		pool := providerpool.New(1, 0)
		throttle := &selfHostedGate{limiter: rate.NewLimiter(rate.Every(interval), 1)}
		starts := make(chan time.Time, 3)
		releaseFirst := make(chan struct{})
		base := musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			if strings.HasSuffix(request.URL.Path, "/first") {
				<-releaseFirst
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
				Request:    request,
			}, nil
		})
		client := &http.Client{
			Transport: &governedTransport{base: base, selfHosted: throttle, selfHostedPool: pool},
			Timeout:   RequestTimeout,
		}

		first := governedTestDo(t, client, context.Background(), "https://mb.example.test/ws/2/first")
		<-starts
		second := governedTestDo(t, client, context.Background(), "https://mb.example.test/ws/2/second")
		third := governedTestDo(t, client, context.Background(), "https://mb.example.test/ws/2/third")
		synctest.Wait()
		// Let every request that escaped the pool in the old ordering finish its
		// throttle wait while the single in-flight request still holds the pool.
		time.Sleep(3 * interval)
		close(releaseFirst)
		if err := <-first; err != nil {
			t.Fatal(err)
		}

		secondStart := <-starts
		thirdStart := <-starts
		if err := <-second; err != nil {
			t.Fatal(err)
		}
		if err := <-third; err != nil {
			t.Fatal(err)
		}
		spacing := secondStart.Sub(thirdStart)
		if spacing < 0 {
			spacing = -spacing
		}
		if spacing < interval {
			t.Fatalf("queued self-hosted requests started %s apart, want at least %s", spacing, interval)
		}
	})
}

func TestPublicGateHoldsPermitUntilBodyEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewPublicRateGateWithWaiter(rate.NewLimiter(1000, 1), time.Now)
		entered := make(chan string, 2)
		pipeReader, pipeWriter := io.Pipe()
		base := musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			entered <- request.URL.Path
			if request.URL.Path == "/ws/2/held" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       pipeReader,
					Request:    request,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
				Request:    request,
			}, nil
		})
		client := &http.Client{Transport: &governedTransport{base: base, gate: gate}, Timeout: RequestTimeout}

		held, err := client.Do(mustRequest(t, "https://musicbrainz.org/ws/2/held"))
		if err != nil {
			t.Fatal(err)
		}
		if got := <-entered; got != "/ws/2/held" {
			t.Fatalf("held path = %q", got)
		}
		waiting := governedTestDo(t, client, context.Background(), "https://musicbrainz.org/ws/2/waiting")
		synctest.Wait()
		select {
		case path := <-entered:
			t.Fatalf("public request %q entered before the held body reached EOF", path)
		default:
		}

		readDone := make(chan string, 1)
		go func() {
			data, _ := io.ReadAll(held.Body)
			readDone <- string(data)
		}()
		if err := pipeWriter.Close(); err != nil {
			t.Fatal(err)
		}
		if got := <-readDone; got != "" {
			t.Fatalf("read body = %q", got)
		}
		if got := <-entered; got != "/ws/2/waiting" {
			t.Fatalf("waiting path = %q", got)
		}
		if err := <-waiting; err != nil {
			t.Fatal(err)
		}
		_ = held.Body.Close()
	})
}

func TestPublicGateClosesRequestBodyWhenAdmissionIsCanceled(t *testing.T) {
	gate := NewPublicRateGateWithWaiter(new(countingRequestWaiter), time.Now)
	baseCalled := false
	base := musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
		baseCalled = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader("{}")),
			Request:    request,
		}, nil
	})
	transport := &governedTransport{base: base, gate: gate}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://musicbrainz.org/ws/2/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	body := new(musicBrainzTrackingBody)
	request.Body = body
	if _, err := transport.RoundTrip(request); err == nil {
		t.Fatal("expected canceled admission error")
	}
	if baseCalled {
		t.Fatal("canceled admission reached the base transport")
	}
	if !body.closed {
		t.Fatal("canceled admission did not close the request body")
	}
}

type musicBrainzTrackingBody struct {
	closed bool
}

func (b *musicBrainzTrackingBody) Read([]byte) (int, error) { return 0, io.EOF }

func (b *musicBrainzTrackingBody) Close() error {
	b.closed = true
	return nil
}

func TestPublicBodyPermitWaitIsCancelable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := NewPublicRateGateWithWaiter(rate.NewLimiter(1000, 1), time.Now)
		entered := make(chan string, 3)
		releaseFirst := make(chan struct{})
		base := musicBrainzTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			entered <- request.URL.Path
			if request.URL.Path == "/ws/2/first" {
				<-releaseFirst
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
				Request:    request,
			}, nil
		})
		client := &http.Client{Transport: &governedTransport{base: base, gate: gate}, Timeout: RequestTimeout}

		first := governedTestDo(t, client, context.Background(), "https://musicbrainz.org/ws/2/first")
		if got := <-entered; got != "/ws/2/first" {
			t.Fatalf("first path = %q", got)
		}
		ctx, cancel := context.WithCancel(context.Background())
		second := governedTestDo(t, client, ctx, "https://musicbrainz.org/ws/2/second")
		synctest.Wait()
		cancel()
		if err := <-second; err == nil {
			t.Fatal("expected canceled body permit wait")
		}
		select {
		case path := <-entered:
			t.Fatalf("canceled request %q reached the base transport", path)
		default:
		}

		close(releaseFirst)
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		third := governedTestDo(t, client, context.Background(), "https://musicbrainz.org/ws/2/third")
		if got := <-entered; got != "/ws/2/third" {
			t.Fatalf("third path = %q", got)
		}
		if err := <-third; err != nil {
			t.Fatalf("body permit was not released after cancellation: %v", err)
		}
	})
}

func mustRequest(t *testing.T, url string) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}
