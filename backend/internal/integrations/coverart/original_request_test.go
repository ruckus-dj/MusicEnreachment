package coverart

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

const budgetCanonical = "https://archive.org/download/mbid-" + testMBID + "/mbid-" + testMBID + "-456.png"
const budgetMirror = "https://node.archive.org/0/items/mbid-" + testMBID + "/mbid-" + testMBID + "-"

type originalRequestLog struct {
	events     []string
	last       *originalRequestToken
	refundErr  error
	consumeErr error
}

func (l *originalRequestLog) reserve(_ context.Context, id string) (OriginalRequest, error) {
	l.events = append(l.events, "reserve:"+id)
	l.last = &originalRequestToken{log: l, id: id}
	return l.last, nil
}

type originalRequestToken struct {
	log *originalRequestLog
	id  string
}

func (r *originalRequestToken) Refund(context.Context) error {
	r.log.events = append(r.log.events, "refund:"+r.id)
	return r.log.refundErr
}

func (r *originalRequestToken) Consume(context.Context) error {
	r.log.events = append(r.log.events, "consume:"+r.id)
	return r.log.consumeErr
}

func budgetResponse(req *http.Request, status int, location string) *http.Response {
	resp := &http.Response{Request: req, StatusCode: status, Header: make(http.Header), Body: http.NoBody}
	if location != "" {
		resp.Header.Set("Location", location)
	}
	if status == http.StatusOK {
		resp.Header.Set("Content-Type", "image/png")
		resp.Body = io.NopCloser(bytes.NewReader(png))
	}
	return resp
}

func TestOriginalRequestIdentityAndRedirectRefunds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		gallery     bool
		locations   []string
		reuse       bool
		wantEvents  []string
		wantProof   string
		wantPending bool
		wantError   bool
	}{
		{name: "direct front", wantPending: true, wantEvents: []string{"reserve:", "wire"}},
		{name: "direct gallery", gallery: true, wantPending: true, wantEvents: []string{"reserve:456", "wire"}},
		{name: "canonical front", locations: []string{budgetCanonical}, wantPending: true, wantProof: "456",
			wantEvents: []string{"reserve:", "wire", "refund:", "reserve:456", "wire"}},
		{name: "canonical gallery", gallery: true, locations: []string{budgetCanonical}, wantPending: true, wantProof: "456",
			wantEvents: []string{"reserve:456", "wire", "refund:456", "reserve:456", "wire"}},
		{name: "gallery redirect never borrows front budget", gallery: true, locations: []string{budgetMirror + "789.png"}, wantPending: true,
			wantEvents: []string{"reserve:456", "wire", "refund:456", "reserve:456", "wire"}},
		{name: "reuse", locations: []string{budgetCanonical}, reuse: true, wantProof: "456",
			wantEvents: []string{"reserve:", "wire", "refund:"}},
		{name: "same continuation", locations: []string{budgetCanonical, budgetMirror + "456.png"}, wantPending: true, wantProof: "456",
			wantEvents: []string{"reserve:", "wire", "refund:", "reserve:456", "wire", "refund:456", "reserve:456", "wire"}},
		{name: "broken continuation", locations: []string{budgetCanonical, budgetMirror + "789.png", budgetCanonical}, wantPending: true,
			wantEvents: []string{"reserve:", "wire", "refund:", "reserve:456", "wire", "refund:456", "reserve:", "wire", "refund:", "reserve:", "wire"}},
		{name: "not exact", locations: []string{budgetCanonical + "?x=1", budgetCanonical}, wantPending: true,
			wantEvents: []string{"reserve:", "wire", "refund:", "reserve:", "wire", "refund:", "reserve:", "wire"}},
		{name: "denied redirect", locations: []string{"https://not-allowlisted.invalid/file.png"}, wantPending: true, wantError: true,
			wantEvents: []string{"reserve:", "wire"}},
		{name: "no redirect proof", locations: []string{""}, wantPending: true, wantError: true,
			wantEvents: []string{"reserve:", "wire"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log originalRequestLog
			wire := 0
			client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				log.events = append(log.events, "wire")
				wire++
				if wire <= len(tc.locations) {
					return budgetResponse(req, http.StatusTemporaryRedirect, tc.locations[wire-1]), nil
				}
				return budgetResponse(req, http.StatusOK, ""), nil
			})})
			options := Options{ReserveOriginal: log.reserve}
			if tc.reuse {
				options.Reuse = func(context.Context, string, string) (bool, error) {
					return true, nil
				}
			}
			var result Result
			var err error
			if tc.gallery {
				result, err = client.DownloadImageWithOptions(t.Context(), testMBID, "456", io.Discard, options)
			} else {
				result, err = client.DownloadFrontWithOptions(t.Context(), testMBID, io.Discard, options)
			}
			if (err != nil) != tc.wantError || result.Found == tc.wantError || result.Reused != tc.reuse || result.OriginalID != tc.wantProof {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if (result.OriginalRequest != nil) != tc.wantPending || tc.wantPending && result.OriginalRequest != log.last {
				t.Fatalf("wrong terminal reservation: %v", result.OriginalRequest)
			}
			if !slices.Equal(log.events, tc.wantEvents) {
				t.Fatalf("events %q, want %q", log.events, tc.wantEvents)
			}
		})
	}
}

func TestOriginalRequestRangeFallbackSettlesPriorDebit(t *testing.T) {
	ackErr := errors.New("settlement acknowledgment lost")
	for _, tc := range []struct {
		name       string
		refundErr  error
		consumeErr error
		wantEvents []string
	}{
		{
			name: "distinct fallback", wantEvents: []string{
				"reserve:", "wire:", "refund:", "reserve:456", "wire:bytes=700-", "consume:456",
				"reserve:", "wire:", "refund:", "reserve:456", "wire:",
			},
		},
		{name: "no next hop after uncertain refund", refundErr: ackErr, wantEvents: []string{"reserve:", "wire:", "refund:"}},
		{name: "no fallback after uncertain consume", consumeErr: ackErr, wantEvents: []string{
			"reserve:", "wire:", "refund:", "reserve:456", "wire:bytes=700-", "consume:456",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := originalRequestLog{refundErr: tc.refundErr, consumeErr: tc.consumeErr}
			client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				rangeHeader := req.Header.Get("Range")
				log.events = append(log.events, "wire:"+rangeHeader)
				switch {
				case req.URL.Host == "coverartarchive.org":
					return budgetResponse(req, http.StatusTemporaryRedirect, budgetCanonical), nil
				case rangeHeader != "":
					return budgetResponse(req, http.StatusRequestedRangeNotSatisfiable, ""), nil
				default:
					return budgetResponse(req, http.StatusOK, ""), nil
				}
			})})
			result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, io.Discard, Options{
				ReserveOriginal: log.reserve,
				Resume: ResumeHooks{Load: func(context.Context, string, string) (Resume, bool, error) {
					return Resume{ImageID: "456", MIME: "image/png", Data: png[:700], Total: int64(len(png)), ETag: `"strong"`}, true, nil
				}},
			})
			if tc.refundErr != nil || tc.consumeErr != nil {
				if !errors.Is(err, ackErr) || result.Found {
					t.Fatalf("result=%+v err=%v, want settlement failure", result, err)
				}
			} else if err != nil || !result.Found {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if result.OriginalRequest != log.last || !slices.Equal(log.events, tc.wantEvents) {
				t.Fatalf("result=%+v events %q, want last reservation and events %q", result, log.events, tc.wantEvents)
			}
		})
	}
}

func TestOriginalRequestSurvivesInterruptedBody(t *testing.T) {
	var log originalRequestLog
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "coverartarchive.org" {
			return budgetResponse(req, http.StatusTemporaryRedirect, budgetCanonical), nil
		}
		resp := budgetResponse(req, http.StatusOK, "")
		resp.Body = &interruptedBody{reader: bytes.NewReader(png[:700]), err: io.ErrUnexpectedEOF}
		resp.ContentLength = int64(len(png))
		resp.Header.Set("ETag", `"strong"`)
		return resp, nil
	})})
	var dst bytes.Buffer
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, &dst, Options{ReserveOriginal: log.reserve})
	if !errors.Is(err, io.ErrUnexpectedEOF) || result.Found || result.Size != 700 ||
		result.OriginalID != "456" || !bytes.Equal(dst.Bytes(), png[:700]) ||
		result.OriginalRequest != log.last || !slices.Equal(log.events, []string{"reserve:", "refund:", "reserve:456"}) {
		t.Fatalf("result=%+v bytes=%d log=%q err=%v", result, dst.Len(), log.events, err)
	}
}

func TestOriginalRequestDeniedOrCancelledAfterAdmission(t *testing.T) {
	denied := errors.New("original request denied")
	for _, tc := range []struct {
		name       string
		refuse     bool
		wantErr    error
		wantEvents []string
	}{
		{name: "denied", refuse: true, wantErr: denied},
		{name: "cancelled after reserving", wantErr: context.Canceled, wantEvents: []string{"reserve:", "refund:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var log originalRequestLog
			client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected dispatch")
				return nil, nil
			})})
			result, err := client.DownloadFrontWithOptions(ctx, testMBID, io.Discard, Options{
				ReserveOriginal: func(ctx context.Context, id string) (OriginalRequest, error) {
					if busy, _, _ := RequestPoolUsage(); busy != 1 {
						t.Fatalf("reservation outside admitted slot: busy=%d", busy)
					}
					if tc.refuse {
						return nil, denied
					}
					cancel()
					return log.reserve(ctx, id)
				},
			})
			if !errors.Is(err, tc.wantErr) || result.OriginalRequest != nil || !slices.Equal(log.events, tc.wantEvents) {
				t.Fatalf("result=%+v events=%q err=%v", result, log.events, err)
			}
		})
	}
}

func TestOriginalRequestCancelledWhileWaitingForListing(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	listingStarted := make(chan struct{})
	releaseListing := make(chan struct{})
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/release/"+testMBID {
			return nil, errors.New("unexpected original dispatch")
		}
		close(listingStarted)
		<-releaseListing
		return &http.Response{Request: req, StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
	})})
	listingDone := make(chan error, 1)
	go func() {
		_, err := client.ListImages(ctx, testMBID)
		listingDone <- err
	}()
	defer func() {
		close(releaseListing)
		if err := <-listingDone; err != nil {
			t.Errorf("listing failed: %v", err)
		}
	}()
	select {
	case <-listingStarted:
	case <-ctx.Done():
		t.Fatal("listing did not reach transport")
	}

	waiting := make(chan struct{}, 1)
	SetRequestPoolObserver(func() {
		if _, _, count := RequestPoolUsage(); count > 0 {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
	})
	defer SetRequestPoolObserver(nil)
	queued, cancelQueued := context.WithCancel(ctx)
	defer cancelQueued()
	var log originalRequestLog
	originalDone := make(chan error, 1)
	go func() {
		_, err := client.DownloadFrontWithOptions(queued, testMBID, io.Discard, Options{ReserveOriginal: log.reserve})
		originalDone <- err
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("original request did not wait for listing")
	}
	cancelQueued()
	if err := <-originalDone; !errors.Is(err, context.Canceled) || len(log.events) != 0 {
		t.Fatalf("cancelled wait err=%v events=%q", err, log.events)
	}
}

func TestOriginalRequestRefundsNativeDialFailure(t *testing.T) {
	dialErr := errors.New("injected dial failure")
	ackErr := errors.New("refund acknowledgment lost")
	for _, tc := range []struct {
		name      string
		cancel    bool
		refundErr error
	}{
		{name: "dial failure"},
		{name: "cancel during dial", cancel: true},
		{name: "uncertain refund", refundErr: ackErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			log := originalRequestLog{refundErr: tc.refundErr}
			var dials atomic.Int32
			releaseDial := make(chan struct{})
			defer close(releaseDial)
			client := NewClient(&http.Client{Transport: &http.Transport{
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					dials.Add(1)
					if tc.cancel {
						cancel()
						// The transport can return without waiting for its dial
						// goroutine; that goroutine cannot dispatch the GET.
						<-releaseDial
					}
					return nil, dialErr
				},
			}})
			result, err := client.DownloadImageWithOptions(ctx, testMBID, "456", io.Discard, Options{ReserveOriginal: log.reserve})
			if err == nil || tc.cancel && !errors.Is(err, context.Canceled) ||
				tc.refundErr != nil && !errors.Is(err, tc.refundErr) ||
				dials.Load() != 1 || !slices.Equal(log.events, []string{"reserve:456", "refund:456"}) {
				t.Fatalf("result=%+v dials=%d events=%q err=%v", result, dials.Load(), log.events, err)
			}
			if tc.refundErr == nil && result.OriginalRequest != nil || tc.refundErr != nil && result.OriginalRequest != log.last {
				t.Fatalf("wrong terminal reservation: %v", result.OriginalRequest)
			}
		})
	}
}

func TestOriginalRequestRefundsNativeTLSFailure(t *testing.T) {
	var originals atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		originals.Add(1)
	}))
	defer server.Close()
	// Unlike server.Client(), this transport doesn't trust the test certificate.
	client, err := newClientWithEndpoint(&http.Client{Transport: &http.Transport{}}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	var log originalRequestLog
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, io.Discard, Options{ReserveOriginal: log.reserve})
	if err == nil || result.OriginalRequest != nil || originals.Load() != 0 ||
		!slices.Equal(log.events, []string{"reserve:", "refund:"}) {
		t.Fatalf("result=%+v requests=%d events=%q err=%v", result, originals.Load(), log.events, err)
	}
}

func TestOriginalRequestRetainsUncertainInjectedTransportFailure(t *testing.T) {
	var log originalRequestLog
	client := NewClient(&http.Client{Transport: coverArtRoundTripFunc(func(*http.Request) (*http.Response, error) {
		log.events = append(log.events, "wire")
		return nil, &net.DNSError{Err: "injected DNS-like failure"}
	})})
	result, err := client.DownloadFrontWithOptions(t.Context(), testMBID, io.Discard, Options{ReserveOriginal: log.reserve})
	if err == nil || result.OriginalRequest != log.last || !slices.Equal(log.events, []string{"reserve:", "wire"}) {
		t.Fatalf("result=%+v events=%q err=%v", result, log.events, err)
	}
}

func TestOriginalRequestNativeTransportDoesNotReplay(t *testing.T) {
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(protocol, func(t *testing.T) {
			var listings, originals atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/release/"+testMBID {
					listings.Add(1)
					if req.Proto != protocol {
						t.Errorf("unbudgeted request used %s, want %s", req.Proto, protocol)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"images":[]}`)
					return
				}
				originals.Add(1)
				if req.Proto != "HTTP/1.1" || req.Header.Get("Connection") != "" || req.Header.Get("Idempotency-Key") != "" {
					t.Errorf("original dispatch protocol=%s headers=%v", req.Proto, req.Header)
				}
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("close original connection before response: %v", err)
					return
				}
				_ = conn.Close()
			}))
			server.EnableHTTP2 = protocol == "HTTP/2.0"
			server.StartTLS()
			defer server.Close()
			client, err := newClientWithEndpoint(server.Client(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.ListImages(t.Context(), testMBID); err != nil {
				t.Fatal(err)
			}
			var log originalRequestLog
			var connections atomic.Int32
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) {
					connections.Add(1)
					if info.Reused {
						t.Error("original request reused a connection")
					}
				},
			})
			result, err := client.DownloadImageWithOptions(ctx, testMBID, "456", io.Discard, Options{ReserveOriginal: log.reserve})
			if err == nil || result.OriginalRequest != log.last || !slices.Equal(log.events, []string{"reserve:456"}) ||
				connections.Load() != 1 || originals.Load() != 1 {
				t.Fatalf("result=%+v events=%q connections=%d requests=%d err=%v", result, log.events, connections.Load(), originals.Load(), err)
			}
			if _, err := client.ListImages(t.Context(), testMBID); err != nil || listings.Load() != 2 {
				t.Fatalf("listings=%d err=%v", listings.Load(), err)
			}
		})
	}
}
