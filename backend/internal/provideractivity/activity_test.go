package provideractivity

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestActivityTracksLimitAndAdmittedResponse(t *testing.T) {
	var changes atomic.Int32
	SetObserver(func() { changes.Add(1) })
	defer SetObserver(nil)

	operationID := uuid.New()
	MarkWaitingLimit(operationID)
	if state, ok := CurrentState(operationID); !ok || state != WaitingLimit {
		t.Fatalf("state after limit = %q, %v", state, ok)
	}
	if changes.Load() != 1 {
		t.Fatalf("observer calls after limit = %d, want 1", changes.Load())
	}
	ctx := WithOperation(context.Background(), operationID)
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
	if state, ok := CurrentState(operationID); !ok || state != WaitingResponse {
		t.Fatalf("state after admission = %q, %v", state, ok)
	}
	if changes.Load() != 2 {
		t.Fatalf("observer calls after response = %d, want 2", changes.Load())
	}
	if err := response.Body.Close(); err != nil {
		t.Fatalf("close response: %v", err)
	}
	if state, ok := CurrentState(operationID); !ok || state != WaitingLimit {
		t.Fatalf("state after body = %q, %v", state, ok)
	}
	if changes.Load() != 3 {
		t.Fatalf("observer calls after body completion = %d, want 3", changes.Load())
	}
	Clear(operationID)
	if _, ok := CurrentState(operationID); ok {
		t.Fatal("cleared operation retained provider state")
	}
}

func TestActivityWithoutOperationIsIgnored(t *testing.T) {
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
