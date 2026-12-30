package musicbrainz

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

func TestLookupDiagnosticsDoNotExposeRequestOrResponse(t *testing.T) {
	const id = "5b11f4ce-a62d-471e-81fc-a69a8278c7da"
	const querySecret = "private-query-marker"
	const authSecret = "private-auth-marker"
	const bodySecret = "private-response-marker"
	const upstreamSecret = "private-upstream-error"
	const host = "private-endpoint.example"
	const deliveryID = "7ef7a82b-64ea-485e-a729-22587d771ea7"
	const childEnv = "MELOTROVE_TEST_MUSICBRAINZ_REDACTION_CHILD"
	auth := BasicAuth{Username: "test", Password: authSecret}
	authHeader := http.Request{Header: make(http.Header)}
	authHeader.SetBasicAuth(auth.Username, auth.Password)
	secrets := []string{querySecret, authSecret, bodySecret, upstreamSecret, host, "Authorization", authHeader.Header.Get("Authorization")}
	if os.Getenv(childEnv) != "1" {
		// Capture the child process's stdout and stderr, including any logger
		// not routed through slog or the standard logger.
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestLookupDiagnosticsDoNotExposeRequestOrResponse$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		for _, secret := range secrets {
			if bytes.Contains(output, []byte(secret)) {
				t.Fatal("provider logs include private material")
			}
		}
		if err != nil {
			t.Fatalf("provider redaction subprocess failed: %v\n%s", err, output)
		}
		for _, field := range []string{deliveryID, `"job_id":42`, `"attempt":2`, `"stage":"http_request"`, `"status":503`, `"wire_duration_us":`} {
			if !bytes.Contains(output, []byte(field)) {
				t.Errorf("diagnostic log lacks %q: %s", field, output)
			}
		}
		events := readExchangeLogs(t, bytes.NewBuffer(bytes.TrimSuffix(output, []byte("PASS\n"))), 4)
		if events[0]["body_read_us"] != nil {
			t.Error("durable lookup logged a body read for a status-only response")
		}
		if events[3]["level"] != "WARN" || events[3]["transport_entered"] != true || events[3]["response_received"] != true ||
			events[3]["basic_attached"] != true || events[3]["basic_challenge"] != true ||
			events[3]["status"] != float64(http.StatusUnauthorized) {
			t.Error("missing redacted authentication diagnostics")
		}
		return
	}

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})))
	delivery := provideractivity.Delivery{OperationID: uuid.MustParse(deliveryID), RiverJobID: 42, Attempt: 2}
	provideractivity.MarkStageForDelivery(delivery, provideractivity.StageReadingCache)
	t.Cleanup(func() { provideractivity.ClearDelivery(delivery) })
	ctx := WithDurableLookupRetries(provideractivity.WithDelivery(t.Context(), delivery))
	provider, err := NewProvider(ProviderOptions{
		BaseURL:   "https://" + host,
		BasicAuth: auth,
		HTTPClient: &http.Client{Transport: musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
			if _, password, _ := req.BasicAuth(); password != authSecret {
				t.Error("provider call did not exercise authentication")
			}
			if query := req.URL.Query().Get("query"); query != "" && !strings.Contains(query, querySecret) {
				t.Error("provider call did not send the search query")
			}
			switch req.URL.Query().Get("query") {
			case querySecret + "-auth":
				return &http.Response{StatusCode: http.StatusUnauthorized,
					Header: http.Header{"Www-Authenticate": {`Basic realm="` + authSecret + `"`}},
					Body:   io.NopCloser(strings.NewReader(bodySecret))}, nil
			case querySecret + "-network":
				return nil, errors.New(upstreamSecret)
			case querySecret + "-decode":
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"created":"` + bodySecret + `"}`))}, nil
			default:
				return &http.Response{StatusCode: http.StatusServiceUnavailable,
					Body: io.NopCloser(strings.NewReader(bodySecret))}, nil
			}
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.LookupRecording(ctx, id)
	if !errors.Is(err, ErrTemporarilyUnavailable) {
		t.Fatal("lookup did not classify HTTP 503")
	}
	code, status, safe := FailureDiagnostic(err)
	if code != "http_status" || status != http.StatusServiceUnavailable || !strings.Contains(safe, "HTTP 503") {
		t.Fatal("unexpected lookup diagnostic")
	}
	for _, secret := range secrets {
		if strings.Contains(safe, secret) || strings.Contains(err.Error(), secret) {
			t.Fatal("lookup error includes private material")
		}
	}
	for _, tt := range []struct {
		suffix string
		want   error
	}{
		{"-network", errNetworkFailure},
		{"-decode", ErrInvalidResponse},
	} {
		_, err := provider.SearchReleases(ctx, querySecret+tt.suffix, 0, 25)
		if !errors.Is(err, tt.want) {
			t.Errorf("search %s did not classify its failure", tt.suffix)
			continue
		}
		for _, secret := range secrets {
			if strings.Contains(err.Error(), secret) {
				t.Error("search error includes private material")
			}
		}
	}
	_, err = provider.SearchReleases(ctx, querySecret+"-auth", 0, 25)
	if _, status, _ := FailureDiagnostic(err); status != http.StatusUnauthorized {
		t.Fatal("authentication failure was not preserved")
	}
}

func TestLookupFailureDistinguishesResponseAndNetworkFailures(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		networkErr error
		wantCode   string
		wantStatus int
	}{
		{name: "empty", status: 200, wantCode: "empty_response"},
		{name: "invalid", status: 200, body: "{invalid", wantCode: "invalid_response"},
		{name: "HTTP error", status: 401, body: "private authentication details", wantCode: "http_status", wantStatus: 401},
		{name: "network error", networkErr: errors.New("private upstream network error"), wantCode: "network_failure"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collector := &responseCollector{directLookup: true}
			ctx := context.WithValue(WithDurableLookupRetries(t.Context()), requestCollectorKey{}, collector)
			transport := &governedTransport{base: musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
				if tt.networkErr != nil {
					return nil, tt.networkErr
				}
				return &http.Response{StatusCode: tt.status, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(tt.body))}, nil
			})}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://private-endpoint.example", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, _ := transport.RoundTrip(request)
			if response != nil {
				_ = response.Body.Close()
			}
			code, status, safe := FailureDiagnostic(safeProviderError(ctx))
			if code != tt.wantCode || status != tt.wantStatus || safe == "" || strings.Contains(safe, "private") {
				t.Fatalf("diagnostic = (%q, %d, %q); want safe %s/%d", code, status, safe, tt.wantCode, tt.wantStatus)
			}
		})
	}
}
