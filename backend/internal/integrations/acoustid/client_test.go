package acoustid

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

const (
	applicationKey = "secret-application-key"
	fingerprint    = "AQAA..."
	recordingID    = "00112233-4455-6677-8899-aabbccddeeff"
	releaseID      = "10112233-4455-6677-8899-aabbccddeeff"
)

func TestFailureDiagnosticAttributesDeadlineToObservedPhase(t *testing.T) {
	for _, tt := range []struct {
		stage provideractivity.Stage
		code  string
	}{
		{stage: provideractivity.StageWaitingHTTPSlot, code: "http_slot_deadline"},
		{stage: provideractivity.StageWaitingRateLimit, code: "rate_limit_deadline"},
		{stage: provideractivity.StageHTTPRequest, code: "http_deadline"},
		{code: "deadline"},
	} {
		t.Run(tt.code, func(t *testing.T) {
			expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer cancel()
			delivery := provideractivity.JobDelivery(42, 1, time.Now())
			ctx := provideractivity.WithDelivery(expired, delivery)
			provideractivity.MarkStageForDelivery(delivery, "")
			t.Cleanup(func() { provideractivity.ClearDelivery(delivery) })
			switch tt.stage {
			case provideractivity.StageWaitingHTTPSlot, provideractivity.StageWaitingRateLimit:
				end := provideractivity.ObserveWait(ctx, tt.stage)
				end(ctx.Err())
			case provideractivity.StageHTTPRequest:
				provideractivity.MarkStage(ctx, tt.stage)
			}
			code, _, safe := FailureDiagnostic(safeRequestFailure(ctx, errors.New("secret-token"), ErrRequest))
			if code != tt.code || strings.Contains(safe, "secret-token") {
				t.Fatalf("deadline diagnostic = %q, %q", code, safe)
			}
		})
	}

	const private = "private.test/" + applicationKey + "/" + fingerprint + "/" + recordingID
	for _, tt := range []struct {
		name  string
		err   error
		want  error
		attrs []any
	}{
		{"queue", context.DeadlineExceeded, errSlotDeadline, nil},
		{"before connection", syscall.ECONNREFUSED, ErrRequest, []any{"failure_phase", "request", "failure_cause", "connection_refused"}},
		{"dns", context.DeadlineExceeded, errHTTPDeadline, []any{"failure_phase", "dns", "failure_cause", "deadline"}},
		{"connect", context.DeadlineExceeded, errHTTPDeadline, []any{"failure_phase", "connect", "failure_cause", "deadline"}},
		{"tls", context.DeadlineExceeded, errHTTPDeadline, []any{"failure_phase", "tls", "failure_cause", "deadline"}},
		{"write", context.DeadlineExceeded, errHTTPDeadline, []any{"failure_phase", "write_request", "failure_cause", "deadline", "connection_reused", false}},
		{"headers", context.DeadlineExceeded, errHTTPDeadline, []any{"failure_phase", "response_headers", "failure_cause", "deadline", "connection_reused", false}},
		{"reused", syscall.ECONNRESET, ErrRequest, []any{"failure_phase", "response_headers", "failure_cause", "connection_reset", "connection_reused", true}},
		{"two connections", syscall.ECONNRESET, ErrRequest, []any{"failure_phase", "request", "failure_cause", "connection_reset"}},
		{"two writes", context.DeadlineExceeded, errHTTPDeadline, []any{"failure_phase", "request", "failure_cause", "deadline"}},
		{"replayed body", io.ErrUnexpectedEOF, ErrResponse, []any{"failure_phase", "body_read", "failure_cause", "unexpected_eof"}},
		{"body", io.ErrUnexpectedEOF, ErrResponse, []any{"failure_phase", "body_read", "failure_cause", "unexpected_eof", "connection_reused", false}},
		{"body deadline", context.DeadlineExceeded, ErrResponse, []any{"failure_phase", "body_read", "failure_cause", "deadline", "connection_reused", false}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			delivery := provideractivity.JobDelivery(42, 1, time.Now())
			provideractivity.MarkStageForDelivery(delivery, "")
			defer provideractivity.ClearDelivery(delivery)
			ctx, attrs := WithFailureDiagnostics(provideractivity.WithDelivery(t.Context(), delivery))
			var trace *httptrace.ClientTrace
			base := acoustidTransportRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				defer func() { _ = req.Body.Close() }()
				err := fmt.Errorf("%s: %w", private, tt.err)
				if tt.name == "queue" {
					provideractivity.ObserveWait(req.Context(), provideractivity.StageWaitingHTTPSlot)(err)
					return nil, err
				}
				if tt.name == "before connection" {
					return nil, err
				}
				trace = httptrace.ContextClientTrace(req.Context())
				trace.DNSStart(httptrace.DNSStartInfo{Host: private})
				if tt.name == "dns" {
					return nil, err
				}
				trace.ConnectStart("tcp", private)
				if tt.name == "connect" {
					return nil, err
				}
				trace.TLSHandshakeStart()
				if tt.name == "tls" {
					trace.ConnectStart("tcp", private)
					return nil, err
				}
				if tt.name == "write" {
					trace.GotConn(httptrace.GotConnInfo{})
					trace.WroteRequest(httptrace.WroteRequestInfo{Err: err})
					return nil, err
				}
				var callbacks sync.WaitGroup
				callbacks.Go(func() { trace.GotConn(httptrace.GotConnInfo{Reused: tt.name == "reused"}) })
				callbacks.Go(func() { trace.WroteRequest(httptrace.WroteRequestInfo{}) })
				callbacks.Go(func() { trace.DNSStart(httptrace.DNSStartInfo{Host: private}) })
				if tt.name == "two connections" || tt.name == "replayed body" {
					callbacks.Go(func() { trace.GotConn(httptrace.GotConnInfo{Reused: true}) })
				}
				if tt.name == "two writes" || tt.name == "replayed body" {
					callbacks.Go(func() { trace.WroteRequest(httptrace.WroteRequestInfo{Err: err}) })
				}
				callbacks.Wait()
				if tt.want == ErrResponse {
					return acoustidTransportResponse(req, http.StatusOK, http.Header{"X-Private": {private}}, io.NopCloser(iotest.ErrReader(err))), nil
				}
				return nil, err
			})
			var transport http.RoundTripper = base
			if tt.name != "queue" {
				transport = provideractivity.ObserveTransport(base)
			}
			_, err := newPublicLookupClient("https://"+private, transport).Lookup(ctx, applicationKey, fingerprint, 1)
			if trace != nil {
				trace.GotConn(httptrace.GotConnInfo{Reused: tt.name != "reused"})
				trace.WroteRequest(httptrace.WroteRequestInfo{Err: errors.New(private)})
			}
			if err != tt.want || !reflect.DeepEqual(attrs(), tt.attrs) {
				t.Fatalf("lookup error and WARN fields = %v, %v", err, attrs())
			}
		})
	}
}

type testWaiter struct {
	calls int
	err   error
}

func (w *testWaiter) Wait(context.Context) error {
	w.calls++
	return w.err
}

// blockingWaiter blocks until the context is done, modeling a limiter that
// cannot make progress, so tests can verify the derived deadline bounds it.
type blockingWaiter struct{}

func (blockingWaiter) Wait(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestLookupPostsGzipRequestAndPreservesDistinctIDs(t *testing.T) {
	responseBody := `{"status":"ok","results":[{"score":0,"recordings":[{"id":"` + recordingID + `","title":"Song","releases":[{"id":"` + releaseID + `"},{"id":"` + strings.ToUpper(releaseID) + `"}],"releasegroups":[{"id":"20112233-4455-6677-8899-aabbccddeeff"}],"tracks":[{"id":"30112233-4455-6677-8899-aabbccddeeff"}]},{"id":"` + strings.ToUpper(recordingID) + `","releases":[{"id":"40112233-4455-6677-8899-aabbccddeeff"}]}]},{"recordings":[{"id":"50112233-4455-6677-8899-aabbccddeeff"}]}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RawQuery != "" {
			t.Errorf("request method/query = %s %q", r.Method, r.URL.RawQuery)
		}
		if strings.Contains(r.URL.String(), applicationKey) {
			t.Error("application key appeared in URL")
		}
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			t.Errorf("Content-Type = %q", got)
		}
		if got := r.Header.Get("Accept-Encoding"); got != "gzip" {
			t.Errorf("Accept-Encoding = %q", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			t.Errorf("parse body: %v", err)
		}
		if form.Get("client") != applicationKey || form.Get("fingerprint") != fingerprint || form.Get("duration") != "0" {
			t.Errorf("unexpected form values: %#v", form)
		}
		// Assert the wire form with an independent literal rather than
		// requestMeta: Encode must emit the four meta tokens joined by "+" so the
		// server decodes them to spaces and splits on whitespace.
		if !strings.Contains(string(body), "meta=recordings+releases+releasegroups+tracks") {
			t.Errorf("meta wire form = %q", string(body))
		}
		metaFields := strings.Fields(form.Get("meta"))
		if len(metaFields) != 4 || metaFields[0] != "recordings" || metaFields[1] != "releases" || metaFields[2] != "releasegroups" || metaFields[3] != "tracks" {
			t.Errorf("meta = %q", form.Get("meta"))
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		writer := gzip.NewWriter(w)
		_, _ = io.WriteString(writer, responseBody)
		_ = writer.Close()
	}))
	defer server.Close()
	waiter := &testWaiter{}
	client := NewClientWithEndpoint(server.Client(), waiter, server.URL)
	result, err := client.Lookup(context.Background(), applicationKey, fingerprint, 0)
	if err != nil {
		t.Fatalf("Lookup() error = %v", err)
	}
	if !result.Available || len(result.Matches) != 2 {
		t.Fatalf("result = %#v", result)
	}
	first := result.Matches[0]
	if first.Score == nil || *first.Score != 0 {
		t.Errorf("zero score must be present, got %#v", first.Score)
	}
	if len(first.RecordingIDs) != 1 || first.RecordingIDs[0] != recordingID {
		t.Errorf("recording IDs = %#v", first.RecordingIDs)
	}
	if len(first.ReleaseIDs) != 2 || first.ReleaseIDs[0] != releaseID || first.ReleaseIDs[1] != "40112233-4455-6677-8899-aabbccddeeff" || len(first.ReleaseGroupIDs) != 1 || len(first.TrackIDs) != 1 {
		t.Errorf("related IDs not preserved: %#v", first)
	}
	if len(first.Raw) == 0 || !strings.Contains(string(first.Raw), `"title":"Song"`) || result.Matches[1].Score != nil {
		t.Errorf("raw/omitted score not preserved: %#v", result.Matches)
	}
	if waiter.calls != 1 {
		t.Errorf("limiter calls = %d", waiter.calls)
	}
}

func TestMissingKeyDoesNotWaitOrRequest(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer server.Close()
	waiter := &testWaiter{}
	result, err := NewClientWithEndpoint(server.Client(), waiter, server.URL).Lookup(context.Background(), " \t", fingerprint, 1)
	if err != nil || result.Available || len(result.Matches) != 0 {
		t.Fatalf("Lookup() = %#v, %v", result, err)
	}
	if waiter.calls != 0 || calls != 0 {
		t.Errorf("waiter/request calls = %d/%d", waiter.calls, calls)
	}
}

func TestLookupScrubsNestedCredentialEchoes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","secret-application-key-field":"secret-application-key","results":[{"score":0,"secret-application-key":"secret-application-key","recordings":[{"id":"`+recordingID+`","title":"secret-application-key"}]}]}`)
	}))
	defer server.Close()
	result, err := NewClientWithEndpoint(server.Client(), nil, server.URL).Lookup(context.Background(), applicationKey, fingerprint, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{result.Raw, result.Matches[0].Raw} {
		if strings.Contains(string(raw), applicationKey) {
			t.Errorf("credential echoed in raw response: %s", raw)
		}
	}
	if !strings.Contains(string(result.Matches[0].Raw), "[REDACTED]") {
		t.Errorf("redacted raw result not preserved: %s", result.Matches[0].Raw)
	}
}

func TestLookupDuration(t *testing.T) {
	if duration, ok := LookupDuration(13.9); !ok || duration != 13 {
		t.Errorf("LookupDuration(13.9) = %d, %v", duration, ok)
	}
	if duration, ok := LookupDuration(0.9); ok || duration != 0 {
		t.Errorf("LookupDuration(0.9) = %d, %v", duration, ok)
	}
}

func TestLookupRejectsInvalidInputWithoutRequest(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer server.Close()
	client := NewClientWithEndpoint(server.Client(), nil, server.URL)
	if _, err := client.Lookup(context.Background(), applicationKey, fingerprint, -1); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("negative duration error = %v", err)
	}
	if calls != 0 {
		t.Errorf("request calls = %d", calls)
	}
}

func TestLookupErrorsAreSafeAndRejectMalformedResponses(t *testing.T) {
	for _, test := range []struct {
		name        string
		contentType string
		status      int
		body        string
		oversized   bool
		wantCode    string
	}{
		{name: "malformed", contentType: "application/json", status: http.StatusOK, body: `{"status":"ok",`, wantCode: "invalid_response"},
		{name: "wrong content type", contentType: "text/plain", status: http.StatusOK, body: applicationKey, wantCode: "invalid_response"},
		{name: "bad score", contentType: "application/json", status: http.StatusOK, body: `{"status":"ok","results":[{"score":1.1}]}`, wantCode: "invalid_response"},
		{name: "remote error", contentType: "application/json", status: http.StatusBadGateway, body: applicationKey, wantCode: "http_status"},
		{name: "oversized", contentType: "application/json", status: http.StatusOK, oversized: true, wantCode: "invalid_response"},
		{name: "empty", contentType: "application/json", status: http.StatusOK, wantCode: "empty_response"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", test.contentType)
				w.WriteHeader(test.status)
				body := test.body
				if test.oversized {
					body = strings.Repeat(" ", MaxResponseSize+1)
				}
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			_, err := NewClientWithEndpoint(server.Client(), nil, server.URL).Lookup(context.Background(), applicationKey, fingerprint, 1)
			if err == nil || strings.Contains(err.Error(), applicationKey) || test.body != "" && strings.Contains(err.Error(), test.body) {
				t.Errorf("unsafe/unexpected error = %v", err)
			}
			code, status, safe := FailureDiagnostic(err)
			if code != test.wantCode || (code == "http_status" && status != test.status) ||
				strings.Contains(safe, applicationKey) || strings.Contains(safe, server.URL) {
				t.Errorf("unexpected diagnostic = %q, %d, %q", code, status, safe)
			}
		})
	}
}

func TestLookupHonorsCancellationAndLimiterFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewClientWithEndpoint(server.Client(), nil, server.URL).Lookup(ctx, applicationKey, fingerprint, 1)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancellation error = %v", err)
	}
	failedWaiter := &testWaiter{err: context.Canceled}
	_, err = NewClientWithEndpoint(server.Client(), failedWaiter, server.URL).Lookup(context.Background(), applicationKey, fingerprint, 1)
	if !errors.Is(err, context.Canceled) || failedWaiter.calls != 1 {
		t.Errorf("limiter error/calls = %v/%d", err, failedWaiter.calls)
	}
}

func TestLookupBoundsBlockingWaiter(t *testing.T) {
	for _, test := range []struct {
		name          string
		clientTimeout time.Duration
		callerTimeout time.Duration
	}{
		{name: "client timeout", clientTimeout: 50 * time.Millisecond},
		{name: "caller deadline earlier than client timeout", clientTimeout: time.Hour, callerTimeout: 50 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
			defer server.Close()
			client := NewClientWithEndpoint(&http.Client{Timeout: test.clientTimeout}, blockingWaiter{}, server.URL)
			ctx := context.Background()
			if test.callerTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, test.callerTimeout)
				defer cancel()
			}
			start := time.Now()
			_, err := client.Lookup(ctx, applicationKey, fingerprint, 1)
			if code, _, _ := FailureDiagnostic(err); code != "admission_deadline" {
				t.Fatalf("blocking waiter error = %v, code=%q; want admission_deadline", err, code)
			}
			if calls != 0 {
				t.Errorf("HTTP calls = %d, want 0", calls)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Errorf("lookup exceeded derived deadline, elapsed = %v", elapsed)
			}
		})
	}
}

func TestValidMBID(t *testing.T) {
	for _, test := range []struct {
		name string
		id   string
		want bool
	}{
		{name: "canonical lowercase", id: "00112233-4455-6677-8899-aabbccddeeff", want: true},
		{name: "canonical uppercase", id: "00112233-4455-6677-8899-AABBCCDDEEFF", want: true},
		{name: "nil uuid", id: "00000000-0000-0000-0000-000000000000", want: false},
		{name: "hyphenless", id: "00112233445566778899aabbccddeeff", want: false},
		{name: "urn prefixed", id: "urn:uuid:00112233-4455-6677-8899-aabbccddeeff", want: false},
		{name: "short", id: "00112233-4455-6677-8899-aabbccddeef", want: false},
		{name: "non hex", id: "00112233-4455-6677-8899-aabbccddeefg", want: false},
		{name: "empty", id: "", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := validMBID(test.id); got != test.want {
				t.Errorf("validMBID(%q) = %v, want %v", test.id, got, test.want)
			}
		})
	}
}

func TestCollectNestedIDsIsDeterministic(t *testing.T) {
	recording := json.RawMessage(`{
		"id": "00112233-4455-6677-8899-aabbccddeeff",
		"releases": [{"id": "10112233-4455-6677-8899-aabbccddeeff"}, {"id": "11112233-4455-6677-8899-aabbccddeeff"}],
		"zeta": {"releases": [{"id": "20112233-4455-6677-8899-aabbccddeeff"}]},
		"alpha": {"releases": [{"id": "30112233-4455-6677-8899-aabbccddeeff"}, {"id": "31112233-4455-6677-8899-aabbccddeeff"}]}
	}`)
	// Sorted-key depth-first traversal, preserving array order: alpha, releases, zeta.
	want := []string{
		"30112233-4455-6677-8899-aabbccddeeff",
		"31112233-4455-6677-8899-aabbccddeeff",
		"10112233-4455-6677-8899-aabbccddeeff",
		"11112233-4455-6677-8899-aabbccddeeff",
		"20112233-4455-6677-8899-aabbccddeeff",
	}
	for i := 0; i < 100; i++ {
		var ids []string
		if err := collectNestedIDs(recording, "releases", &ids); err != nil {
			t.Fatalf("collectNestedIDs() error = %v", err)
		}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("iteration %d: ids = %#v, want %#v", i, ids, want)
		}
	}
}

func TestVerifyApplicationKeyUsesTrackProbeAndAcceptsEmptyResult(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RawQuery != "" {
			t.Errorf("request method/query = %s %q", r.Method, r.URL.RawQuery)
		}
		if strings.Contains(r.URL.String(), applicationKey) {
			t.Error("application key appeared in URL")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			t.Errorf("parse body: %v", err)
		}
		if form.Get("client") != applicationKey || form.Get("trackid") != "00000000-0000-4000-8000-000000000000" {
			t.Errorf("unexpected probe form: %#v", form)
		}
		if form.Get("fingerprint") != "" || form.Get("duration") != "" || form.Get("meta") != "" {
			t.Errorf("probe sent data beyond client/trackid: %#v", form)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","results":[]}`)
	}))
	defer server.Close()
	waiter := &testWaiter{}
	if err := NewClientWithEndpoint(server.Client(), waiter, server.URL).VerifyApplicationKey(context.Background(), applicationKey); err != nil {
		t.Fatalf("VerifyApplicationKey() error = %v", err)
	}
	if waiter.calls != 1 {
		t.Errorf("limiter calls = %d", waiter.calls)
	}
}

func TestVerifyApplicationKeyDistinguishesRejectionFromUpstreamFailure(t *testing.T) {
	const upstreamText = "recognizable upstream diagnostic"
	for _, test := range []struct {
		name        string
		status      int
		body        string
		contentType string
		want        error
	}{
		{name: "rejected", status: http.StatusBadRequest, contentType: "application/json", body: `{"status":"error","error":{"code":4,"message":"` + upstreamText + `"}}`, want: ErrApplicationKeyRejected},
		{name: "error code four with 200 is unavailable", status: http.StatusOK, contentType: "application/json", body: `{"status":"error","error":{"code":4,"message":"` + upstreamText + `"}}`, want: ErrResponse},
		{name: "user code missing key is not proven", status: http.StatusOK, contentType: "application/json", body: `{"status":"error","error":{"code":21,"message":"` + upstreamText + `"}}`, want: ErrResponse},
		{name: "bad request not code four", status: http.StatusBadRequest, contentType: "application/json", body: `{"status":"error","error":{"code":5,"message":"` + upstreamText + `"}}`, want: ErrResponse},
		{name: "rate limited", status: http.StatusTooManyRequests, contentType: "application/json", body: upstreamText, want: ErrResponse},
		{name: "server failure", status: http.StatusInternalServerError, contentType: "text/plain", body: upstreamText, want: ErrResponse},
		{name: "malformed", status: http.StatusOK, contentType: "application/json", body: `{"status":"ok"`, want: ErrResponse},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", test.contentType)
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			err := NewClientWithEndpoint(server.Client(), nil, server.URL).VerifyApplicationKey(context.Background(), applicationKey)
			if !errors.Is(err, test.want) {
				t.Fatalf("VerifyApplicationKey() error = %v, want %v", err, test.want)
			}
			if strings.Contains(err.Error(), applicationKey) || strings.Contains(err.Error(), upstreamText) {
				t.Fatalf("verification error leaked credential or upstream text: %v", err)
			}
		})
	}
}

func TestVerifyApplicationKeyDoesNotFollowRedirects(t *testing.T) {
	var redirected bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/target" {
			redirected = true
		}
		w.Header().Set("Location", "/target")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = io.WriteString(w, `{"status":"ok","results":[]}`)
	}))
	defer server.Close()
	if err := NewClientWithEndpoint(server.Client(), nil, server.URL).VerifyApplicationKey(context.Background(), applicationKey); !errors.Is(err, ErrResponse) {
		t.Fatalf("redirect error = %v, want ErrResponse", err)
	}
	if redirected {
		t.Fatal("credential-bearing verification request followed a redirect")
	}
}
