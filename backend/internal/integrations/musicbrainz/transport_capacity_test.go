package musicbrainz

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
)

// The fake base is the HTTP dispatch boundary, not the pool admission boundary.
// Each dispatch stays in flight until the test explicitly releases it.
func TestGovernedTransportDispatchCapacity(t *testing.T) {
	t.Run("self-hosted resize and drain", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pool := providerpool.New(4, 0)
			gate := new(SelfHostedRateGate)
			gate.Configure(0)
			entered := make(chan struct{}, 6)
			release := make(chan struct{})
			done := make(chan error, 6)
			var active, peak, events atomic.Int32
			base := musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
				n := active.Add(1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				events.Add(1)
				entered <- struct{}{}
				<-release
				active.Add(-1)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
			})
			transport := &governedTransport{base: base, gate: NewPublicRateGate(), selfHostedPool: pool, sharedSelfHosted: gate}
			for range 6 {
				go func() {
					req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://self-hosted.invalid/ws/2/", nil)
					resp, err := transport.RoundTrip(req)
					if err == nil {
						err = resp.Body.Close()
					}
					done <- err
				}()
			}
			synctest.Wait()
			check := func(busy, limit, waiting int, wire, count int32) {
				t.Helper()
				b, l, w := pool.Usage()
				if b != busy || l != limit || w != waiting || active.Load() != wire || events.Load() != count {
					t.Fatalf("slots=%d/%d waiting=%d wire=%d events=%d; want %d/%d waiting=%d wire=%d events=%d",
						b, l, w, active.Load(), events.Load(), busy, limit, waiting, wire, count)
				}
			}
			check(4, 4, 2, 4, 4)
			t.Logf("first grants: busy=4 waiting=2; actual HTTP active=4 events=4")
			pool.SetLimit(2)
			check(4, 2, 2, 4, 4)
			for _, want := range []struct {
				busy, waiting int
				wire, events  int32
			}{
				{3, 2, 3, 4}, {2, 2, 2, 4}, {2, 1, 2, 5},
			} {
				release <- struct{}{}
				synctest.Wait()
				check(want.busy, 2, want.waiting, want.wire, want.events)
			}
			pool.SetLimit(4)
			synctest.Wait()
			check(3, 4, 0, 3, 6)
			for range 3 {
				release <- struct{}{}
			}
			for range 6 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			check(0, 4, 0, 0, 6)
			if peak.Load() != 4 {
				t.Fatalf("HTTP dispatch peak=%d, want 4", peak.Load())
			}
		})
	})

	t.Run("public remains serial", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pool := providerpool.New(4, 0)
			gate := NewPublicRateGate()
			release := make(chan struct{})
			entered := make(chan struct{}, 4)
			done := make(chan error, 4)
			var active, peak, events atomic.Int32
			base := musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
				n := active.Add(1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				events.Add(1)
				entered <- struct{}{}
				<-release
				active.Add(-1)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
			})
			transport := &governedTransport{base: base, gate: gate, selfHostedPool: pool}
			for range 4 {
				go func() {
					req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://musicbrainz.org/ws/2/", nil)
					resp, err := transport.RoundTrip(req)
					if err == nil {
						err = resp.Body.Close()
					}
					done <- err
				}()
			}
			synctest.Wait()
			busy, limit, waiting := gate.bodyPool.Usage()
			if busy != 1 || limit != 1 || waiting != 0 || active.Load() != 1 || events.Load() != 1 {
				t.Fatalf("first public grant: slots=%d/%d waiting=%d active=%d events=%d", busy, limit, waiting, active.Load(), events.Load())
			}
			t.Logf("first grant: busy=1 waiting=0; actual HTTP active=1 events=1 (other requests wait at public dispatch gate)")
			for range 4 {
				<-entered
				release <- struct{}{}
			}
			for range 4 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if peak.Load() != 1 || events.Load() != 4 {
				t.Fatalf("public HTTP peak=%d events=%d, want 1 and 4", peak.Load(), events.Load())
			}
			if b, l, w := pool.Usage(); b != 0 || l != 4 || w != 0 {
				t.Fatalf("public requests consumed self-hosted pool: %d/%d waiting=%d", b, l, w)
			}
		})
	})
}

// Unlike the synthetic routing test above, this exercises a native HTTP
// transport and actual loopback handlers. Bodies remain open after headers.
func TestGovernedTransportLocalHTTPBodyCloseReleasesSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := make(chan int, 5)
	exited := make(chan int, 5)
	var active, peak, events atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		n := active.Add(1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		events.Add(1)
		started <- id
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		active.Add(-1)
		exited <- id
	}))
	defer server.Close()
	pool := providerpool.New(4, 0)
	changes := make(chan struct{}, 1)
	pool.SetChangeObserver(func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	})
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	defer base.CloseIdleConnections()
	gate := new(SelfHostedRateGate)
	gate.Configure(0)
	transport := &governedTransport{base: base, gate: NewPublicRateGate(), selfHostedPool: pool, sharedSelfHosted: gate}
	type result struct {
		id   int
		resp *http.Response
		err  error
	}
	results := make(chan result, 5)
	fifthAdmitted := make(chan struct{})
	allowFifth := make(chan struct{})
	launch := func(id int) {
		go func() {
			reqCtx := ctx
			if id == 4 {
				reqCtx = WithPreWireCheck(ctx, func(ctx context.Context) error {
					close(fifthAdmitted)
					select {
					case <-allowFifth:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			}
			req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, server.URL+"/"+strconv.Itoa(id), nil)
			resp, err := transport.RoundTrip(req)
			results <- result{id, resp, err}
		}()
	}
	receive := func(ch <-chan int) int {
		t.Helper()
		select {
		case id := <-ch:
			return id
		case <-ctx.Done():
			t.Fatal("timed out waiting for handler")
			return -1
		}
	}
	responses := make(map[int]*http.Response)
	defer func() {
		cancel()
		for _, resp := range responses {
			_ = resp.Body.Close()
		}
	}()
	for id := range 4 {
		launch(id)
	}
	for range 4 {
		receive(started)
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatal(r.err)
			}
			responses[r.id] = r.resp
		case <-ctx.Done():
			t.Fatal("timed out waiting for response headers")
		}
	}
	launch(4)
	for {
		b, l, w := pool.Usage()
		if b == 4 && l == 4 && w == 1 {
			break
		}
		select {
		case <-changes:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for fifth slot: busy=%d limit=%d waiting=%d", b, l, w)
		}
	}
	if active.Load() != 4 || events.Load() != 4 {
		t.Fatalf("first epoch server active=%d events=%d, want 4 and 4", active.Load(), events.Load())
	}
	t.Log("first epoch: pool busy=4 waiting=1; server active=4 events=4")
	if err := responses[0].Body.Close(); err != nil {
		t.Fatal(err)
	}
	delete(responses, 0)
	if id := receive(exited); id != 0 {
		t.Fatalf("closed handler %d, want 0", id)
	}
	select {
	case <-fifthAdmitted:
	case <-ctx.Done():
		t.Fatal("body close did not admit fifth request")
	}
	if b, l, w := pool.Usage(); b != 4 || l != 4 || w != 0 {
		t.Fatalf("after close pool busy=%d limit=%d waiting=%d", b, l, w)
	}
	close(allowFifth)
	if id := receive(started); id != 4 {
		t.Fatalf("second epoch handler=%d, want 4", id)
	}
	select {
	case r := <-results:
		if r.err != nil {
			t.Fatal(r.err)
		}
		responses[r.id] = r.resp
	case <-ctx.Done():
		t.Fatal("timed out waiting for fifth response")
	}
	if active.Load() != 4 || peak.Load() != 4 || events.Load() != 5 {
		t.Fatalf("second epoch server active=%d peak=%d events=%d, want 4, 4, 5", active.Load(), peak.Load(), events.Load())
	}
	for id, resp := range responses {
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		delete(responses, id)
	}
	for range 4 {
		receive(exited)
	}
	if b, l, w := pool.Usage(); b != 0 || l != 4 || w != 0 {
		t.Fatalf("after closing bodies pool busy=%d limit=%d waiting=%d", b, l, w)
	}
}
