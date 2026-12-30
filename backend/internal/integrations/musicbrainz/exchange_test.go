package musicbrainz

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
)

func captureExchangeLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := new(bytes.Buffer)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func readExchangeLogs(t *testing.T, logs *bytes.Buffer, count int) []map[string]any {
	t.Helper()
	var exchanges []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event["msg"] != "musicbrainz HTTP exchange completed" {
			if event["stage"] == "http_request" {
				t.Fatalf("unexpected HTTP stage log: %s", line)
			}
			continue
		}
		exchanges = append(exchanges, event)
	}
	if len(exchanges) != count {
		t.Fatalf("got %d exchange logs, want %d:\n%s", len(exchanges), count, logs)
	}
	return exchanges
}

func newExchangeRequest(t *testing.T, ctx context.Context, endpoint string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func requireExchangeFields(t *testing.T, event map[string]any, want map[string]any, absent ...string) {
	t.Helper()
	for key, value := range want {
		if event[key] != value {
			t.Errorf("%s = %v, want %v", key, event[key], value)
		}
	}
	for _, key := range absent {
		if _, ok := event[key]; ok {
			t.Errorf("%s should be absent, got %v", key, event[key])
		}
	}
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

type exchangeWaiterFunc func(context.Context) error

func (f exchangeWaiterFunc) Wait(ctx context.Context) error { return f(ctx) }

func TestExchangeSeparatesDispatchRateAndPoolAdmission(t *testing.T) {
	logs := captureExchangeLogs(t)
	synctest.Test(t, func(t *testing.T) {
		pool := providerpool.New(1, 0)
		gate := &PublicRateGate{
			waiter: exchangeWaiterFunc(func(context.Context) error { time.Sleep(2 * time.Millisecond); return nil }),
			now:    time.Now, bodyPool: pool, dispatch: make(chan struct{}, 1),
		}
		transport := &governedTransport{gate: gate, base: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
			time.Sleep(4 * time.Millisecond)
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})}
		req := newExchangeRequest(t, t.Context(), "https://musicbrainz.org/")
		occupied, err := pool.Transport(musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			resp, err := transport.RoundTrip(req)
			if err == nil {
				err = resp.Body.Close()
			}
			done <- err
		}()
		synctest.Wait()
		time.Sleep(time.Millisecond)
		gate.dispatch <- struct{}{}
		time.Sleep(5 * time.Millisecond) // 2 ms in the rate gate, then 3 ms waiting on the pool.
		_ = occupied.Body.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		event := readExchangeLogs(t, logs, 1)[0]
		requireExchangeFields(t, event, map[string]any{
			"dispatch_slot_wait_us": float64(1000), "rate_admission_us": float64(2000), "pool_wait_us": float64(3000),
			"wire_duration_us": float64(4000), "status": float64(200),
		}, "pool_pacing_wait_us", "body_read_us")
	})
}

func TestExchangePhasesExcludePreWireAndIncludeBoundedRead(t *testing.T) {
	logs := captureExchangeLogs(t)
	synctest.Test(t, func(t *testing.T) {
		const secret = "secret-marker"
		originalCalls := 0
		original := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { originalCalls++ }}
		ctx := httptrace.WithClientTrace(t.Context(), original)
		ctx = context.WithValue(ctx, requestCollectorKey{}, &responseCollector{kind: requestRecordingLookup, directLookup: true})
		ctx = WithPreWireCheck(ctx, func(ctx context.Context) error {
			if httptrace.ContextClientTrace(ctx) != original {
				t.Error("exchange trace installed before pre-wire check")
			}
			time.Sleep(time.Second)
			return nil
		})
		req := newExchangeRequest(t, ctx, "https://"+secret+".example/"+secret+"?name="+secret)
		req.SetBasicAuth(secret, secret)
		req.Header.Set("X-Test", secret)
		transport := &governedTransport{base: musicBrainzTestRoundTripper(func(wire *http.Request) (*http.Response, error) {
			if !reflect.DeepEqual(wire.Header, req.Header) {
				t.Error("transport modified outbound headers")
			}
			trace := httptrace.ContextClientTrace(wire.Context())
			if trace == nil || trace == original {
				t.Fatal("wire context lacks a fresh trace")
			}
			trace.DNSStart(httptrace.DNSStartInfo{Host: secret})
			time.Sleep(time.Millisecond)
			trace.DNSDone(httptrace.DNSDoneInfo{})
			trace.ConnectStart("tcp", secret)
			time.Sleep(2 * time.Millisecond)
			trace.ConnectDone("tcp", secret, nil)
			trace.TLSHandshakeStart()
			time.Sleep(3 * time.Millisecond)
			trace.TLSHandshakeDone(tls.ConnectionState{}, nil)
			trace.GotConn(httptrace.GotConnInfo{})
			time.Sleep(time.Millisecond)
			trace.WroteRequest(httptrace.WroteRequestInfo{})
			time.Sleep(4 * time.Millisecond)
			trace.GotFirstResponseByte()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Private": {secret}},
				Body: io.NopCloser(readFunc(func(p []byte) (int, error) {
					time.Sleep(5 * time.Millisecond)
					// Even a callback during body collection belongs outside the
					// snapshot frozen at the end of the underlying RoundTrip.
					trace.ConnectDone("tcp", secret, errors.New(secret))
					return copy(p, secret), io.EOF
				}))}, nil
		})}
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if originalCalls != 1 || httptrace.ContextClientTrace(req.Context()) != original {
			t.Fatal("the caller's trace was not composed without mutation")
		}
		event := readExchangeLogs(t, logs, 1)[0]
		requireExchangeFields(t, event, map[string]any{
			"request_kind": "recording_lookup", "status": float64(200), "reason": "ok",
			"dns_us": float64(1000), "connect_us": float64(2000), "tls_us": float64(3000),
			"connect_dones": float64(1), "connection_reused": false,
			"wrote_request_us": float64(7000), "wrote_request_ok": true,
			"first_response_header_byte_us": float64(11000), "wrote_request_to_first_response_header_byte_us": float64(4000),
			"body_read_us": float64(5000), "wire_duration_us": float64(16000),
		}, "pool_wait_us", "dispatch_slot_wait_us", "rate_admission_us")
		if event["correlation_id"] == nil || !strings.HasSuffix(event["started_at"].(string), "Z") {
			t.Fatal("missing local correlation ID or UTC timestamp")
		}
		if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), req.Header.Get("Authorization")) ||
			strings.Contains(logs.String(), "X-Private") || strings.Contains(logs.String(), "X-Test") {
			t.Fatal("exchange log disclosed private material")
		}
	})
}

func TestExchangeNativeTLSAndIsolatedConnections(t *testing.T) {
	logs := captureExchangeLogs(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"5b11f4ce-a62d-471e-81fc-a69a8278c7da"}`)
	}))
	defer server.Close()
	base := server.Client().Transport.(*http.Transport).Clone()
	defer base.CloseIdleConnections()
	client := NewClientWithHTTPClient(&http.Client{Transport: &governedTransport{base: base}})
	for range 2 {
		if result := client.CheckConnectivity(t.Context(), "self-hosted", server.URL); !result.Success {
			t.Fatalf("local probe failed: %s", result.Error)
		}
	}
	events := readExchangeLogs(t, logs, 2)
	for _, event := range events {
		requireExchangeFields(t, event, map[string]any{"request_kind": "connectivity", "status": float64(200)}, "dns_us")
		for _, field := range []string{"wrote_request_us", "first_response_header_byte_us", "body_read_us"} {
			if event[field] == nil {
				t.Errorf("missing native callback %s", field)
			}
		}
		requireExchangeFields(t, event, map[string]any{"connection_reused": false})
		for _, field := range []string{"connect_us", "tls_us"} {
			if event[field] == nil {
				t.Errorf("missing native callback %s", field)
			}
		}
	}
	if events[0]["correlation_id"] == events[1]["correlation_id"] {
		t.Fatal("two exchanges shared an ID")
	}
}

func TestExchangeStatusObservationAtWireDeadline(t *testing.T) {
	for _, scenario := range []string{"late status", "late status with error", "body deadline", "no response"} {
		t.Run(scenario, func(t *testing.T) {
			logs := captureExchangeLogs(t)
			if scenario == "no response" {
				slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
			}
			synctest.Test(t, func(t *testing.T) {
				ctx := context.WithValue(t.Context(), requestCollectorKey{}, &responseCollector{kind: requestArtistSearch})
				transport := &governedTransport{base: musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					switch scenario {
					case "late status with error":
						<-req.Context().Done()
						return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, req.Context().Err()
					case "late status":
						<-req.Context().Done()
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
					case "body deadline":
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(readFunc(func([]byte) (int, error) {
							<-req.Context().Done()
							return 0, req.Context().Err()
						}))}, nil
					default:
						httptrace.ContextClientTrace(req.Context()).GotFirstResponseByte()
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
				})}
				resp, err := transport.RoundTrip(newExchangeRequest(t, ctx, "https://self-hosted.example/"))
				if scenario == "late status" {
					if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
						t.Fatalf("instrumentation changed transport result: response=%v error=%v", resp, err)
					}
					_ = resp.Body.Close()
				} else if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("transport did not preserve deadline, got %v", err)
				}
				event := readExchangeLogs(t, logs, 1)[0]
				requireExchangeFields(t, event, map[string]any{
					"reason": "http_deadline", "response_received": scenario != "no response",
					"response_late": strings.HasPrefix(scenario, "late status"), "wrote_request_trace": "unknown",
				}, "wrote_request_us", "connection_reused", "dns_us", "first_response_header_byte_us")
				if scenario == "no response" {
					requireExchangeFields(t, event, map[string]any{"level": "INFO", "first_response_header_byte_count": float64(1)})
				}
				if scenario == "body deadline" {
					requireExchangeFields(t, event, map[string]any{"status": float64(200), "body_read_us": float64(RequestTimeout.Microseconds())})
				} else {
					requireExchangeFields(t, event, nil, "status")
				}
			})
		})
	}
}

func TestFailureDurationUsesObservedExchange(t *testing.T) {
	const networkDelay = 23 * time.Millisecond
	for _, tt := range []struct {
		name        string
		lookup      bool
		cancelFirst bool
		transport   musicBrainzTestRoundTripper
		wantReason  string
		wantStatus  int
		wantMillis  *int
	}{
		{
			name: "mandatory search transport deadline",
			transport: func(req *http.Request) (*http.Response, error) {
				ctx, cancel := context.WithTimeout(req.Context(), networkDelay)
				defer cancel()
				<-ctx.Done()
				return nil, ctx.Err()
			},
			wantReason: "http_deadline", wantMillis: new(int(networkDelay.Milliseconds())),
		},
		{
			name: "mandatory search measured zero",
			transport: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
			},
			wantReason: "http_status", wantStatus: http.StatusUnauthorized, wantMillis: new(0),
		},
		{
			name: "mandatory search unseen response",
			transport: func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			},
		},
		{
			name: "mandatory search cancelled before wire", cancelFirst: true,
			wantReason: "cancelled",
		},
		{
			name: "mandatory search transport cancellation with active context",
			transport: func(req *http.Request) (*http.Response, error) {
				time.Sleep(networkDelay)
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				return nil, context.Canceled
			},
			wantReason: "cancelled",
		},
		{
			name: "mandatory search deadline reported as cancellation",
			transport: func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, context.Canceled
			},
			wantReason: "http_deadline",
		},
		{
			name: "exact lookup transport cancellation with active context", lookup: true,
			transport: func(req *http.Request) (*http.Response, error) {
				time.Sleep(networkDelay)
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				return nil, context.Canceled
			},
			wantReason: "network_failure",
		},
		{
			name: "exact lookup deadline while reading observed response", lookup: true,
			transport: func(req *http.Request) (*http.Response, error) {
				time.Sleep(11 * time.Millisecond)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(readFunc(func([]byte) (int, error) {
					time.Sleep(networkDelay - 11*time.Millisecond)
					return 0, context.DeadlineExceeded
				}))}, nil
			},
			wantReason: "http_deadline", wantMillis: new(int(networkDelay.Milliseconds())),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider, err := NewProvider(ProviderOptions{
					BaseURL: "https://self-hosted.example",
					HTTPClient: &http.Client{Transport: musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
						if tt.transport == nil {
							t.Fatal("cancellation during the pre-wire check allowed a dispatch")
						}
						return tt.transport(req)
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx = WithPreWireCheck(ctx, func(context.Context) error {
					time.Sleep(3 * time.Second) // Not part of the HTTP exchange.
					if tt.cancelFirst {
						cancel()
					}
					return nil
				})
				if tt.lookup {
					_, err = provider.LookupArtist(WithDurableLookupRetries(ctx), "6a097417-63d6-4bdb-b52c-0f559c53c6b8")
				} else {
					_, err = provider.SearchArtists(WithMandatoryArtistSearchDispatch(ctx), "fixture artist", 0, 1)
				}
				reason, status, _ := FailureDiagnostic(err)
				if err == nil || (tt.wantReason != "" && (reason != tt.wantReason || status != tt.wantStatus)) {
					t.Fatalf("diagnostic = %s/%d; want %s/%d", reason, status, tt.wantReason, tt.wantStatus)
				}
				facts := deliverydiagnostic.FactsOf(err)
				if tt.wantMillis == nil {
					if facts.DurationMS != nil || facts.DurationBasis != "" {
						t.Fatalf("unexpected duration in %+v", facts)
					}
				} else if facts.DurationMS == nil || *facts.DurationMS != *tt.wantMillis ||
					facts.DurationBasis != deliverydiagnostic.DurationBasisHTTPExchange {
					t.Fatalf("duration = %v/%s; want %d ms/http_exchange", facts.DurationMS, facts.DurationBasis, *tt.wantMillis)
				}
			})
		})
	}
}

func TestLookupFailureDurationIncludesInvalidOrEmptyResponses(t *testing.T) {
	const id = "6a097417-63d6-4bdb-b52c-0f559c53c6b8"
	const bodyDuration = 19 * time.Millisecond
	for _, tt := range []struct {
		name    string
		lookup  func(*Provider, context.Context, string) (LookupResult, error)
		body    string
		durable bool
		wantErr error
	}{
		{"empty artist", (*Provider).LookupArtist, "", true, ErrEmptyResponse},
		{"invalid release", (*Provider).LookupRelease, `{"id":"` + id + `"}`, true, ErrInvalidResponse},
		{"malformed recording", (*Provider).LookupRecording, `{malformed`, true, ErrInvalidResponse},
		{"non-durable lookup", (*Provider).LookupArtist, "", false, ErrEmptyResponse},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider, err := NewProvider(ProviderOptions{
					BaseURL: "https://self-hosted.example",
					HTTPClient: &http.Client{Transport: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body: io.NopCloser(readFunc(func(p []byte) (int, error) {
								time.Sleep(bodyDuration)
								return copy(p, tt.body), io.EOF
							})),
						}, nil
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx := t.Context()
				if tt.durable {
					ctx = WithDurableLookupRetries(ctx)
				}
				_, err = tt.lookup(provider, ctx, id)
				if !errors.Is(err, tt.wantErr) || err.Error() != tt.wantErr.Error() {
					t.Fatalf("lookup error = %v; want unchanged safe error %v", err, tt.wantErr)
				}
				facts := deliverydiagnostic.FactsOf(err)
				if !tt.durable {
					if facts.DurationMS != nil || facts.DurationBasis != "" {
						t.Fatalf("non-durable lookup attached duration: %+v", facts)
					}
				} else if facts.DurationMS == nil || *facts.DurationMS != int(bodyDuration.Milliseconds()) ||
					facts.DurationBasis != deliverydiagnostic.DurationBasisHTTPExchange {
					t.Fatalf("lookup did not retain the %s exchange duration: %+v", bodyDuration, facts)
				}
			})
		})
	}
}

func TestExchangeStatusObservationAtCancellation(t *testing.T) {
	for _, scenario := range []string{"status after cancellation", "body after cancellation"} {
		t.Run(scenario, func(t *testing.T) {
			logs := captureExchangeLogs(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = context.WithValue(ctx, requestCollectorKey{}, &responseCollector{kind: requestArtistSearch})
			transport := &governedTransport{base: musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
				if scenario == "status after cancellation" {
					cancel()
					<-req.Context().Done()
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(readFunc(func([]byte) (int, error) {
					cancel()
					<-req.Context().Done()
					return 0, req.Context().Err()
				}))}, nil
			})}
			resp, err := transport.RoundTrip(newExchangeRequest(t, ctx, "https://self-hosted.example/"))
			event := readExchangeLogs(t, logs, 1)[0]
			if scenario == "status after cancellation" {
				if err != nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
					t.Fatalf("transport changed the late response: response=%v error=%v", resp, err)
				}
				_ = resp.Body.Close()
				requireExchangeFields(t, event, map[string]any{"reason": "cancelled"}, "status")
			} else {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("transport did not preserve cancellation, got %v", err)
				}
				requireExchangeFields(t, event, map[string]any{"reason": "cancelled", "status": float64(200)})
			}
		})
	}
}

func TestExchangeReportsNon200SuccessfulClassStatus(t *testing.T) {
	logs := captureExchangeLogs(t)
	const endpoint = "https://self-hosted.example"
	base := musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(emptyArtistSearchPage))}, nil
	})
	client := NewClientWithHTTPClient(&http.Client{Transport: &governedTransport{base: base}})
	if result := client.CheckConnectivity(t.Context(), "self-hosted", endpoint); result.Success || result.Error != "unexpected status: 201" {
		t.Fatalf("connectivity must require HTTP 200: %+v", result)
	}
	provider, err := NewProvider(ProviderOptions{BaseURL: endpoint, HTTPClient: &http.Client{Transport: base}})
	if err != nil {
		t.Fatal(err)
	}
	// Search accepts a valid page on another 2xx. The HTTP diagnostic records
	// the non-200 status without changing that business outcome.
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	stamp := deliverydiagnostic.ExecutionStamp{JobID: 73, Attempt: 2, AttemptedAt: time.Unix(100, 1)}
	ctx := deliverydiagnostic.WithExecutionStamp(t.Context(), stamp)
	if _, err := provider.SearchArtists(ctx, "artist", 0, 25); err != nil {
		t.Fatalf("search rejected valid HTTP 201 page: %v", err)
	}
	events := readExchangeLogs(t, logs, 2)
	requireExchangeFields(t, events[0], map[string]any{"request_kind": "connectivity", "reason": "http_status", "status": float64(201)}, "body_read_us")
	requireExchangeFields(t, events[1], map[string]any{
		"level": "INFO", "request_kind": "artist_search", "reason": "http_status", "status": float64(201),
		"diagnostic_ref": stamp.Reference(), "transport_entered": true, "response_received": true,
		"response_late": false, "wrote_request_trace": "unknown",
	}, "started_at", "body_read_us", "wrote_request_success_count", "wrote_request_error_count")
	if events[1]["correlation_id"] == nil || events[1]["wire_duration_us"] == nil || events[1]["duration_us"] == nil {
		t.Fatal("missing exchange identity or timing")
	}
}

func TestExchangeRedirectAndAmbiguousTrace(t *testing.T) {
	logs := captureExchangeLogs(t)
	var traces []*httptrace.ClientTrace
	originalCalls := 0
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{ConnectStart: func(_, _ string) { originalCalls++ }})
	ctx = context.WithValue(ctx, requestCollectorKey{}, &responseCollector{kind: requestReleaseSearch})
	client := &http.Client{Transport: &governedTransport{base: musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		trace := httptrace.ContextClientTrace(req.Context())
		traces = append(traces, trace)
		if len(traces) == 1 {
			for _, reused := range []bool{true, false} {
				trace.GotConn(httptrace.GotConnInfo{Reused: reused})
				trace.ConnectStart("tcp", "private-address")
				trace.ConnectDone("tcp", "private-address", nil)
				var writeErr error
				if reused {
					writeErr = errors.New("private-redirect")
				}
				trace.WroteRequest(httptrace.WroteRequestInfo{Err: writeErr})
			}
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"/private-redirect"}},
				Body: http.NoBody}, nil
		}
		traces[0].ConnectStart("tcp", "late-address")
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}}
	resp, err := client.Do(newExchangeRequest(t, ctx, "https://self-hosted.example/"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(traces) != 2 || traces[0] == traces[1] || originalCalls != 3 {
		t.Fatal("expected a fresh composed trace per hop and prior hooks even after freeze")
	}
	events := readExchangeLogs(t, logs, 2)
	requireExchangeFields(t, events[0], map[string]any{"request_kind": "release_search", "status": float64(302),
		"wrote_request_success_count": float64(1), "wrote_request_error_count": float64(1),
		"connect_starts": float64(2), "connect_dones": float64(2), "got_conn_count": float64(2), "wrote_request_count": float64(2)},
		"connect_us", "connection_reused", "wrote_request_us")
	requireExchangeFields(t, events[1], map[string]any{"request_kind": "release_search", "status": float64(200)},
		"connect_starts", "connection_reused", "wrote_request_us", "first_response_header_byte_us")
	if events[0]["correlation_id"] == events[1]["correlation_id"] || strings.Contains(logs.String(), "private-redirect") {
		t.Fatal("redirect hop reused an ID or leaked its route")
	}
}

func TestExchangeTraceFreezeWithConcurrentHooks(t *testing.T) {
	trace := &exchangeTrace{}
	hooks := trace.hooks()
	hooks.ConnectStart("tcp", "address")
	var workers sync.WaitGroup
	for range 20 {
		workers.Go(func() {
			hooks.WroteRequest(httptrace.WroteRequestInfo{})
			hooks.ConnectStart("tcp", "address")
			hooks.ConnectDone("tcp", "address", nil)
		})
	}
	frozen := trace.freeze()
	workers.Wait()
	hooks.WroteRequest(httptrace.WroteRequestInfo{})
	hooks.ConnectDone("tcp", "late-address", nil)
	if after := trace.freeze(); after != frozen || frozen.connectStart.count == 0 || frozen.writeSuccesses != frozen.wroteRequest.count {
		t.Fatal("callback mutated a frozen snapshot")
	}
}
