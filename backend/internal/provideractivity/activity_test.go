package provideractivity

import (
	"context"
	"net/http"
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
