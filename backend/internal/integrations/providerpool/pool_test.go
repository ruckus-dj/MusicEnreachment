package providerpool_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func testRequest(t *testing.T, ctx context.Context, path string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://provider.example"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func testResponse(request *http.Request, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       body,
		Request:    request,
	}
}

func testDo(t *testing.T, client *http.Client, ctx context.Context, path string) chan error {
	t.Helper()
	request := testRequest(t, ctx, path)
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

func TestPoolOnlyReportsAnActualSlotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(1, 0)
		deliveries := [2]provideractivity.Delivery{
			{OperationID: uuid.New(), RiverJobID: 1, Attempt: 1},
			{OperationID: uuid.New(), RiverJobID: 2, Attempt: 1},
		}
		for _, delivery := range deliveries {
			provideractivity.MarkStageForDelivery(delivery, provideractivity.StageReadingCache)
			defer provideractivity.ClearDelivery(delivery)
		}
		client := &http.Client{Transport: pool.Transport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == "/first" {
				if stage, _ := provideractivity.CurrentStage(deliveries[0]); stage != provideractivity.StageReadingCache {
					t.Errorf("immediate admission unexpectedly changed state to %q", stage)
				}
			}
			return testResponse(request, io.NopCloser(strings.NewReader("body"))), nil
		}))}
		first := provideractivity.WithDelivery(t.Context(), deliveries[0])
		held, err := client.Do(testRequest(t, first, "/first"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = held.Body.Close() }()
		second := provideractivity.WithDelivery(t.Context(), deliveries[1])
		done := testDo(t, client, second, "/second")
		synctest.Wait()
		if stage, _ := provideractivity.CurrentStage(deliveries[1]); stage != provideractivity.StageWaitingHTTPSlot {
			t.Errorf("blocked delivery reports %q, want confirmed slot wait", stage)
		}
		if err := held.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPoolUsageAndObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(1, 0)
		changes := make(chan struct{}, 20)
		pool.SetChangeObserver(func() {
			// Reading usage from the callback must not deadlock.
			pool.Usage()
			changes <- struct{}{}
		})
		check := func(busy, limit, waiting int) {
			t.Helper()
			b, l, w := pool.Usage()
			if b != busy || l != limit || w != waiting {
				t.Fatalf("Usage() = (%d, %d, %d), want (%d, %d, %d)", b, l, w, busy, limit, waiting)
			}
		}
		drain := func() int {
			count := len(changes)
			for range count {
				<-changes
			}
			return count
		}
		client := &http.Client{Transport: pool.Transport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return testResponse(request, io.NopCloser(strings.NewReader("body"))), nil
		}))}
		check(0, 1, 0)
		held, err := client.Do(testRequest(t, context.Background(), "/held"))
		if err != nil {
			t.Fatal(err)
		}
		check(1, 1, 0)
		if drain() == 0 {
			t.Fatal("acquisition did not notify observer")
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := testDo(t, client, ctx, "/waiting")
		synctest.Wait()
		check(1, 1, 1)
		if drain() == 0 {
			t.Fatal("queueing did not notify observer")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request: %v", err)
		}
		check(1, 1, 0)
		if drain() == 0 {
			t.Fatal("cancellation did not notify observer")
		}
		if _, err := io.ReadAll(held.Body); err != nil {
			t.Fatal(err)
		}
		check(0, 1, 0)
		if drain() != 1 {
			t.Fatal("EOF should notify once")
		}
		_ = held.Body.Close()
		if drain() != 0 {
			t.Fatal("close after EOF notified again")
		}
		pool.SetLimit(2)
		check(0, 2, 0)
		if drain() != 1 {
			t.Fatal("limit change should notify once")
		}
		pool.SetChangeObserver(nil)
	})
}

func TestPoolObserverConcurrentReplacement(t *testing.T) {
	pool := providerpool.New(1, 0)
	client := &http.Client{Transport: pool.Transport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
	}))}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			pool.SetChangeObserver(func() { pool.Usage() })
			pool.SetChangeObserver(nil)
		}
	}()
	for range 100 {
		response, err := client.Do(testRequest(t, context.Background(), "/"))
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	wg.Wait()
}

func TestPoolLimitsConcurrentRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(2, 0)
		entered := make(chan string, 3)
		releases := map[string]chan struct{}{
			"/one": make(chan struct{}), "/two": make(chan struct{}), "/three": make(chan struct{}),
		}
		var mu sync.Mutex
		inFlight, peak := 0, 0
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			mu.Lock()
			inFlight++
			if inFlight > peak {
				peak = inFlight
			}
			mu.Unlock()
			entered <- request.URL.Path
			<-releases[request.URL.Path]
			mu.Lock()
			inFlight--
			mu.Unlock()
			return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
		})
		client := &http.Client{Transport: pool.Transport(base)}

		first := testDo(t, client, context.Background(), "/one")
		second := testDo(t, client, context.Background(), "/two")
		if got := <-entered; got != "/one" && got != "/two" {
			t.Fatalf("unexpected first path %q", got)
		}
		if got := <-entered; got != "/one" && got != "/two" {
			t.Fatalf("unexpected second path %q", got)
		}
		third := testDo(t, client, context.Background(), "/three")
		synctest.Wait()
		select {
		case path := <-entered:
			t.Fatalf("third request %q entered while two were in flight", path)
		default:
		}

		close(releases["/one"])
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if got := <-entered; got != "/three" {
			t.Fatalf("third request path = %q, want /three", got)
		}
		close(releases["/two"])
		close(releases["/three"])
		if err := <-second; err != nil {
			t.Fatal(err)
		}
		if err := <-third; err != nil {
			t.Fatal(err)
		}

		mu.Lock()
		got := peak
		mu.Unlock()
		if got != 2 {
			t.Fatalf("peak in-flight requests = %d, want 2", got)
		}
	})
}

func TestPoolHoldsPermitUntilBodyEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(1, 0)
		entered := make(chan string, 2)
		pipeReader, pipeWriter := io.Pipe()
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			entered <- request.URL.Path
			if request.URL.Path == "/held" {
				return testResponse(request, pipeReader), nil
			}
			return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
		})
		client := &http.Client{Transport: pool.Transport(base)}

		held, err := client.Do(testRequest(t, context.Background(), "/held"))
		if err != nil {
			t.Fatal(err)
		}
		if got := <-entered; got != "/held" {
			t.Fatalf("entered path = %q", got)
		}
		waiting := testDo(t, client, context.Background(), "/waiting")
		synctest.Wait()
		select {
		case path := <-entered:
			t.Fatalf("request %q entered before the held body reached EOF", path)
		default:
		}

		readDone := make(chan string, 1)
		go func() {
			data, _ := io.ReadAll(held.Body)
			readDone <- string(data)
		}()
		if _, err := pipeWriter.Write([]byte("partial")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case path := <-entered:
			t.Fatalf("request %q entered before the held body reached EOF", path)
		default:
		}

		if err := pipeWriter.Close(); err != nil {
			t.Fatal(err)
		}
		if got := <-readDone; got != "partial" {
			t.Fatalf("read body = %q, want partial", got)
		}
		if got := <-entered; got != "/waiting" {
			t.Fatalf("waiting request path = %q", got)
		}
		if err := <-waiting; err != nil {
			t.Fatal(err)
		}
		_ = held.Body.Close()
	})
}

func TestPoolResizeKeepsOpenResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(2, 0)
		client := &http.Client{Transport: pool.Transport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return testResponse(request, io.NopCloser(strings.NewReader("body"))), nil
		}))}
		open := func(path string) *http.Response {
			t.Helper()
			response, err := client.Do(testRequest(t, t.Context(), path))
			if err != nil {
				t.Fatal(err)
			}
			return response
		}
		first, second := open("/one"), open("/two")
		pool.SetLimit(1)
		pending := testDo(t, client, t.Context(), "/pending")
		expectBlocked := func() {
			t.Helper()
			synctest.Wait()
			select {
			case err := <-pending:
				t.Fatalf("new request finished while at or above the limit: %v", err)
			default:
			}
		}
		expectBlocked()
		if err := first.Body.Close(); err != nil {
			t.Fatal(err)
		}
		expectBlocked()

		pool.SetLimit(2)
		if err := <-pending; err != nil {
			t.Fatal(err)
		}
		if body, err := io.ReadAll(second.Body); err != nil || string(body) != "body" {
			t.Fatalf("response after resize: %q, %v", body, err)
		}
		if err := second.Body.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPoolReleasesPermitOnBodyClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(1, 0)
		entered := make(chan string, 2)
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			entered <- request.URL.Path
			return testResponse(request, io.NopCloser(strings.NewReader("body"))), nil
		})
		client := &http.Client{Transport: pool.Transport(base)}

		held, err := client.Do(testRequest(t, context.Background(), "/held"))
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		waiting := testDo(t, client, context.Background(), "/waiting")
		synctest.Wait()
		select {
		case path := <-entered:
			t.Fatalf("request %q entered before the held body was closed", path)
		default:
		}
		if err := held.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if got := <-entered; got != "/waiting" {
			t.Fatalf("waiting request path = %q", got)
		}
		if err := <-waiting; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPoolReleasesPermitOnRoundTripError(t *testing.T) {
	pool := providerpool.New(1, 0)
	var calls int
	base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("boom")
		}
		return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
	})
	client := &http.Client{Transport: pool.Transport(base)}

	if _, err := client.Do(testRequest(t, context.Background(), "/error")); err == nil {
		t.Fatal("expected first request error")
	}
	response, err := client.Do(testRequest(t, context.Background(), "/retry"))
	if err != nil {
		t.Fatalf("permit was not released after round trip error: %v", err)
	}
	_ = response.Body.Close()
}

func TestPoolWaitForPermitIsCancelable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(1, 0)
		entered := make(chan string, 3)
		releaseFirst := make(chan struct{})
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			entered <- request.URL.Path
			if request.URL.Path == "/first" {
				<-releaseFirst
			}
			return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
		})
		client := &http.Client{Transport: pool.Transport(base)}

		first := testDo(t, client, context.Background(), "/first")
		if got := <-entered; got != "/first" {
			t.Fatalf("entered path = %q", got)
		}
		ctx, cancel := context.WithCancel(context.Background())
		second := testDo(t, client, ctx, "/second")
		synctest.Wait()
		cancel()
		if err := <-second; !errors.Is(err, context.Canceled) {
			t.Fatalf("second request error = %v, want context.Canceled", err)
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
		third := testDo(t, client, context.Background(), "/third")
		if got := <-entered; got != "/third" {
			t.Fatalf("third request path = %q", got)
		}
		if err := <-third; err != nil {
			t.Fatalf("permit was not released after cancellation: %v", err)
		}
	})
}

func TestPoolPriorityPreservesFIFOWithinEachLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(1, 0)
		entered := make(chan string, 6)
		client := &http.Client{Transport: pool.Transport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			entered <- request.URL.Path
			return testResponse(request, io.NopCloser(strings.NewReader("body"))), nil
		}))}
		held, err := client.Do(testRequest(t, t.Context(), "/held"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = held.Body.Close() }()
		<-entered
		queue := func(ctx context.Context, path string) chan error {
			t.Helper()
			done := testDo(t, client, ctx, path)
			synctest.Wait()
			return done
		}
		ordinaryOne := queue(t.Context(), "/ordinary-one")
		otherPool := providerpool.New(1, 0)
		ordinaryTwo := queue(otherPool.WithPriority(t.Context()), "/ordinary-two")
		priority := pool.WithPriority(t.Context())
		ctx, cancel := context.WithCancel(priority)
		defer cancel()
		canceled := queue(ctx, "/canceled")
		priorityOne := queue(priority, "/priority-one")
		priorityTwo := queue(priority, "/priority-two")
		if busy, limit, waiting := pool.Usage(); busy != 1 || limit != 1 || waiting != 5 || len(entered) != 0 {
			t.Fatalf("held request was preempted or queue leaked: usage=(%d,%d,%d), entered=%d", busy, limit, waiting, len(entered))
		}
		cancel()
		// Race cancellation against the grant of the first priority permit.
		_ = held.Body.Close()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled priority request: %v", err)
		}
		for _, next := range []struct {
			path string
			done <-chan error
		}{
			{"/priority-one", priorityOne}, {"/priority-two", priorityTwo},
			{"/ordinary-one", ordinaryOne}, {"/ordinary-two", ordinaryTwo},
		} {
			if got := <-entered; got != next.path {
				t.Fatalf("dispatch order: got %q, want %q", got, next.path)
			}
			if err := <-next.done; err != nil {
				t.Fatal(err)
			}
		}
		if busy, limit, waiting := pool.Usage(); busy != 0 || limit != 1 || waiting != 0 || len(entered) != 0 {
			t.Fatalf("after drain: usage=(%d,%d,%d), entered=%d", busy, limit, waiting, len(entered))
		}
	})
}

type trackingBody struct {
	mu     sync.Mutex
	closed bool
}

func (b *trackingBody) Read([]byte) (int, error) { return 0, io.EOF }

func (b *trackingBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}

func (b *trackingBody) wasClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func TestPoolClosesRequestBodyWhenPermitWaitIsCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(1, 0)
		baseEntered := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			baseEntered <- struct{}{}
			<-releaseFirst
			return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
		})
		transport := pool.Transport(base)

		firstRequest := testRequest(t, context.Background(), "/first")
		firstDone := make(chan *http.Response, 1)
		go func() {
			response, _ := transport.RoundTrip(firstRequest)
			firstDone <- response
		}()
		<-baseEntered

		body := new(trackingBody)
		ctx, cancel := context.WithCancel(context.Background())
		request := testRequest(t, ctx, "/canceled")
		request.Body = body
		canceledDone := make(chan error, 1)
		go func() {
			_, err := transport.RoundTrip(request)
			canceledDone <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-canceledDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request error = %v", err)
		}
		if !body.wasClosed() {
			t.Fatal("canceled request body was not closed")
		}

		close(releaseFirst)
		response := <-firstDone
		if response != nil {
			_ = response.Body.Close()
		}
	})
}

func TestPoolCanceledSpacingWaitReservesNoSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		pool := providerpool.New(2, interval)
		starts := make(chan time.Time, 3)
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
		})
		client := &http.Client{Transport: pool.Transport(base)}

		held, err := client.Do(testRequest(t, context.Background(), "/first"))
		if err != nil {
			t.Fatal(err)
		}
		firstStart := <-starts

		ctx, cancel := context.WithCancel(context.Background())
		second := testDo(t, client, ctx, "/second")
		synctest.Wait()
		cancel()
		if err := <-second; !errors.Is(err, context.Canceled) {
			t.Fatalf("second request error = %v, want context.Canceled", err)
		}

		third := testDo(t, client, context.Background(), "/third")
		thirdStart := <-starts
		if got := thirdStart.Sub(firstStart); got != interval {
			t.Fatalf("third start spacing = %s, want exactly %s", got, interval)
		}
		if err := <-third; err != nil {
			t.Fatal(err)
		}
		_ = held.Body.Close()
	})
}

func TestPoolZeroIntervalDoesNotSpaceStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(2, 0)
		starts := make(chan time.Time, 2)
		base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			starts <- time.Now()
			return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
		})
		client := &http.Client{Transport: pool.Transport(base)}

		first := testDo(t, client, context.Background(), "/first")
		second := testDo(t, client, context.Background(), "/second")
		firstStart := <-starts
		secondStart := <-starts
		if !firstStart.Equal(secondStart) {
			t.Fatalf("zero interval introduced spacing: %s vs %s", firstStart, secondStart)
		}
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if err := <-second; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPoolsAreIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		firstPool := providerpool.New(1, 0)
		secondPool := providerpool.New(1, 0)
		releaseFirst := make(chan struct{})
		firstEntered := make(chan string, 2)
		secondEntered := make(chan string, 1)
		firstBase := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			firstEntered <- request.URL.Path
			<-releaseFirst
			return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
		})
		secondBase := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			secondEntered <- request.URL.Path
			return testResponse(request, io.NopCloser(strings.NewReader(""))), nil
		})
		firstClient := &http.Client{Transport: firstPool.Transport(firstBase)}
		secondClient := &http.Client{Transport: secondPool.Transport(secondBase)}

		blocked := testDo(t, firstClient, context.Background(), "/blocked")
		<-firstEntered
		queued := testDo(t, firstClient, context.Background(), "/queued")
		synctest.Wait()
		select {
		case path := <-firstEntered:
			t.Fatalf("second request %q bypassed the first pool", path)
		default:
		}

		independent := testDo(t, secondClient, context.Background(), "/independent")
		synctest.Wait()
		select {
		case got := <-secondEntered:
			if got != "/independent" {
				t.Fatalf("second pool entered path = %q", got)
			}
		default:
			t.Fatal("a blocked pool delayed an independent pool")
		}
		if err := <-independent; err != nil {
			t.Fatal(err)
		}

		close(releaseFirst)
		if err := <-blocked; err != nil {
			t.Fatal(err)
		}
		if got := <-firstEntered; got != "/queued" {
			t.Fatalf("queued request path = %q", got)
		}
		if err := <-queued; err != nil {
			t.Fatal(err)
		}
	})
}
