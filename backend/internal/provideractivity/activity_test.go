package provideractivity

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestStageTracksHTTPAndProcessing(t *testing.T) {
	var changes atomic.Int32
	SetObserver(func() { changes.Add(1) })
	defer SetObserver(nil)

	delivery := Delivery{OperationID: uuid.New(), RiverJobID: 42, Attempt: 1}
	MarkStageForDelivery(delivery, StageReadingCache)
	if snapshot, ok := Current(delivery); !ok || snapshot.Stage != StageReadingCache {
		t.Fatalf("stage after cache = %+v, %v", snapshot, ok)
	}
	if changes.Load() != 1 {
		t.Fatalf("observer calls after cache = %d, want 1", changes.Load())
	}
	ctx := WithDelivery(context.Background(), delivery)
	transport := ObserveTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/ws/2/release", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if snapshot, ok := Current(delivery); !ok || snapshot.Stage != StageHTTPRequest {
		t.Fatalf("stage after admission = %+v, %v", snapshot, ok)
	}
	if changes.Load() != 2 {
		t.Fatalf("observer calls after response = %d, want 2", changes.Load())
	}
	if err := response.Body.Close(); err != nil {
		t.Fatalf("close response: %v", err)
	}
	if snapshot, ok := Current(delivery); !ok || snapshot.Stage != StageProcessingResponse {
		t.Fatalf("stage after body = %+v, %v", snapshot, ok)
	}
	if changes.Load() != 3 {
		t.Fatalf("observer calls after body completion = %d, want 3", changes.Load())
	}
	ClearDelivery(delivery)
	MarkStage(ctx, StageProcessingResponse)
	if _, ok := Current(delivery); ok {
		t.Fatal("cleared delivery retained provider stage")
	}
}

func TestForeignDeliveryCannotOverwriteOrClear(t *testing.T) {
	operationID := uuid.New()
	owner := Delivery{OperationID: operationID, RiverJobID: 7, Attempt: 2, ExecutionEpoch: 5}
	foreign := Delivery{OperationID: operationID, RiverJobID: 7, Attempt: 2, ExecutionEpoch: 3}
	MarkStageForDelivery(owner, StageHTTPRequest)

	MarkStageForDelivery(foreign, StageWaitingRateLimit)
	if snapshot, _ := Current(owner); snapshot.Stage != StageHTTPRequest || snapshot.Delivery != owner {
		t.Fatalf("foreign stage overwrote owner: %+v", snapshot)
	}
	ClearDelivery(foreign)
	if _, ok := Current(owner); !ok {
		t.Fatal("foreign clear removed owner stage")
	}
	ClearDelivery(owner)
	if _, ok := Current(owner); ok {
		t.Fatal("owner clear retained stage")
	}
}

func TestDeferredRetryKeepsSavedSchedule(t *testing.T) {
	delivery := Delivery{OperationID: uuid.New(), RiverJobID: 3, Attempt: 1}
	retryAt := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	ctx := WithDelivery(context.Background(), delivery)
	MarkStageForDelivery(delivery, StageReadingCache)
	defer ClearDelivery(delivery)
	MarkDeferredRetry(ctx, retryAt)

	snapshot, ok := Current(delivery)
	if !ok || snapshot.Stage != StageDeferredRetry || snapshot.RetryAt == nil || !snapshot.RetryAt.Equal(retryAt) {
		t.Fatalf("deferred retry = %+v, %v", snapshot, ok)
	}
}

func TestActivityWithoutDeliveryIsIgnored(t *testing.T) {
	MarkStage(context.Background(), StageHTTPRequest)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := ObserveTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))
	if _, err := transport.RoundTrip(request); err != nil {
		t.Fatalf("round trip: %v", err)
	}
}

func TestSuccessfulWaitDoesNotClaimHTTPOrStayWaiting(t *testing.T) {
	delivery := JobDelivery(42, 1, time.Now())
	ctx := WithDelivery(t.Context(), delivery)
	MarkStageForDelivery(delivery, "")
	t.Cleanup(func() { ClearDelivery(delivery) })
	end := ObserveWait(ctx, StageWaitingHTTPSlot)
	if stage, _ := CurrentStage(delivery); stage != StageWaitingHTTPSlot {
		t.Fatalf("queued stage = %q", stage)
	}
	end(nil)
	if stage, ok := CurrentStage(delivery); ok {
		t.Fatalf("after admission, before dispatch = %q", stage)
	}
	end = ObserveWait(ctx, StageWaitingRateLimit)
	end(context.DeadlineExceeded)
	if stage, ok := CurrentStage(delivery); ok {
		t.Fatalf("failed wait still appears active: %q", stage)
	}
	if stage := FailedStage(ctx); stage != StageWaitingRateLimit {
		t.Fatalf("deadline lost the wait attribution: %q", stage)
	}
}

func TestLateResponseCannotReplaceNewerHTTPStage(t *testing.T) {
	delivery := JobDelivery(42, 1, time.Now())
	ctx := WithDelivery(t.Context(), delivery)
	MarkStageForDelivery(delivery, "")
	t.Cleanup(func() { ClearDelivery(delivery) })
	transport := ObserveTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	older, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = newer.Body.Close() }()
	if err := older.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if stage, _ := CurrentStage(delivery); stage != StageHTTPRequest {
		t.Fatalf("closing the older response replaced the new HTTP stage with %q", stage)
	}
}

func TestExecutionScopeCannotClearNewerStepOrDelivery(t *testing.T) {
	old := JobDelivery(42, 1, time.Now())
	oldCtx := WithDelivery(t.Context(), old)
	MarkStageForDelivery(old, "")
	finishReading := ObserveExecution(oldCtx, StageReadingState)
	finishPreparing := ObserveExecution(oldCtx, StagePreparingFile)
	finishReading(nil)
	if step := CurrentExecution(old); step != StagePreparingFile {
		t.Fatalf("old scope removed preparation: %q", step)
	}
	ClearDelivery(old)
	newer := JobDelivery(42, 1, old.AttemptedAt.Add(time.Second))
	MarkStageForDelivery(newer, "")
	defer ClearDelivery(newer)
	finishInstalling := ObserveExecution(WithDelivery(t.Context(), newer), StageInstallingFile)
	defer finishInstalling(nil)
	finishPreparing(nil)
	if CurrentExecution(old) != "" || CurrentExecution(newer) != StageInstallingFile {
		t.Fatal("late scope recreated a completed delivery or cleared the newer one")
	}
}

func TestFailedExecutionReportsSafeStageAtDefaultLevel(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	delivery := JobDelivery(57, 2, time.Now())
	ctx := WithDelivery(t.Context(), delivery)
	MarkStageForDelivery(delivery, "")
	t.Cleanup(func() { ClearDelivery(delivery) })
	ObserveExecution(ctx, StageReadingState)(nil)
	ObserveExecution(ctx, StagePreparingFile)(errors.New("private source path"))
	output := logs.String()
	for _, field := range []string{`"job_id":57`, `"attempt":2`, `"stage":"preparing_file"`, `"reason":"reason_unknown"`} {
		if !strings.Contains(output, field) {
			t.Errorf("missing %s in %s", field, output)
		}
	}
	if strings.Contains(output, "private source path") || strings.Contains(output, "reading_state") {
		t.Fatalf("unexpected stage diagnostics: %s", output)
	}
}

func TestProviderWireDiagnosticsOnlyLogSafeFields(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	delivery := JobDelivery(55, 2, time.Now())
	ctx := WithDelivery(t.Context(), delivery)
	MarkStageForDelivery(delivery, "")
	t.Cleanup(func() { ClearDelivery(delivery) })
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/?token=secret-url", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "secret-auth")

	failed := ObserveTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("secret-error")
	}))
	if _, err := failed.RoundTrip(request); err == nil {
		t.Fatal("wanted transport error")
	}
	if stage, active := CurrentStage(delivery); active || FailedStage(ctx) != StageHTTPRequest {
		t.Fatalf("completed network failure left active stage %q or lost failure attribution", stage)
	}
	unavailable := ObserveTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}))
	response, err := unavailable.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	output := logs.String()
	if strings.Contains(output, "secret-") || strings.Contains(output, request.URL.Host) {
		t.Fatalf("unsafe provider timing: %s", output)
	}
	for _, field := range []string{`"job_id":55`, `"attempt":2`, `"stage":"http_request"`,
		`"reason":"network_failure"`, `"reason":"http_status"`, `"http_status":503`, `"duration_ms":`} {
		if !strings.Contains(output, field) {
			t.Errorf("missing %s in %s", field, output)
		}
	}
}
