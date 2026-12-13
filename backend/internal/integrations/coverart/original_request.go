package coverart

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

// originalRequestTransport belongs to one download attempt. Client.Do runs
// each RoundTrip and redirect callback in order; no response body mutates it.
type originalRequestTransport struct {
	base        http.RoundTripper
	reserve     func(context.Context, string) (OriginalRequest, error)
	originalID  string
	pending     OriginalRequest
	err         error
	bodyCapable bool // terminal hop could have supplied original bytes
	started     time.Time
	httpStatus  int
	failure     string
}

func (t *originalRequestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.started, t.httpStatus, t.failure = time.Time{}, 0, ""
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	base := t.base
	native, isolatedNative := base.(*http.Transport)
	if isolatedNative {
		// Native HTTP/1 can replay a GET on a reused connection, and HTTP/2
		// can retry independently. Use a fresh HTTP/1 pool per exchange without
		// modifying the shared transport or adding a Connection header.
		isolated := native.Clone()
		isolated.Protocols = new(http.Protocols)
		isolated.Protocols.SetHTTP1(true)
		isolated.TLSNextProto = nil
		if isolated.TLSClientConfig != nil {
			isolated.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
		defer isolated.CloseIdleConnections()
		base = isolated
	}
	t.pending, t.err = t.reserve(ctx, t.originalID)
	if t.err != nil {
		return nil, t.err
	}
	if t.pending == nil {
		t.err = errors.New("cover art original request reservation is unavailable")
		return nil, t.err
	}
	if err := ctx.Err(); err != nil {
		// Admission succeeded but nothing was dispatched.
		if refundErr := t.refund(ctx); refundErr != nil {
			return nil, refundErr
		}
		return nil, err
	}
	var gotConn atomic.Bool
	if isolatedNative {
		// In Go 1.27 net/http/transport.go, getConn calls GotConn synchronously
		// on the HTTP/1 request path, before returning the connection to
		// roundTrip. Only persistConn.roundTrip queues the GET for writing.
		// A background dial can outlive a canceled getConn, but cannot queue
		// a GET. This proof applies only to our isolated native HTTP/1 path.
		req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
		}))
	}
	t.started = time.Now()
	response, err := provideractivity.ObserveTransport(base).RoundTrip(req)
	if isolatedNative && err != nil && response == nil && !gotConn.Load() {
		if refundErr := t.refund(ctx); refundErr != nil {
			return nil, refundErr
		}
		return response, err
	}
	// No response headers can mean a deadline after dispatch. If we did get
	// headers, only full and partial image responses can carry the original.
	t.bodyCapable = response == nil || response.StatusCode == http.StatusOK || response.StatusCode == http.StatusPartialContent
	// A non-cooperative transport can return headers after the request
	// ended. Do not attribute those to the claim. Headers observed here
	// remain valid if the context expires later while reading the body.
	if err == nil && response != nil && ctx.Err() == nil {
		t.httpStatus = response.StatusCode
	}
	if err != nil {
		t.failure = coverHTTPFailureReason(err)
	}
	return response, err
}

func (t *originalRequestTransport) refund(ctx context.Context) error {
	t.bodyCapable = false
	t.started, t.httpStatus, t.failure = time.Time{}, 0, ""
	if t.pending != nil {
		if err := settleOriginalRequest(ctx, t.pending.Refund); err != nil {
			t.err = fmt.Errorf("refund cover art original request: %w", err)
			return t.err
		}
		t.pending = nil
	}
	return nil
}

func settleOriginalRequest(ctx context.Context, settle func(context.Context) error) error {
	// Settlement is necessary even if the request was just cancelled.
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return settle(settleCtx)
}
