// Package provideractivity tracks the in-process wait state of durable provider
// operations. It is a read-only dashboard signal, never a work queue.
package provideractivity

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
)

// State is the provider-specific wait reported by the Operations dashboard.
type State string

const (
	// WaitingLimit means the operation has not started a provider HTTP request
	// yet, either because its delivery was not claimed or because a shared
	// provider rate/concurrency gate is full.
	WaitingLimit State = "waiting_limit"
	// WaitingResponse means a provider request has been admitted and its
	// response is in flight or being consumed.
	WaitingResponse State = "waiting_response"
)

type operationContextKey struct{}

var (
	states   sync.Map // map[uuid.UUID]State
	observer atomic.Pointer[func()]
)

// SetObserver installs a wake-up for actual wait-state transitions. The
// observer must be cheap; coalescing belongs to the receiver.
func SetObserver(notify func()) {
	if notify == nil {
		observer.Store(nil)
		return
	}
	observer.Store(&notify)
}

func notifyChange() {
	if notify := observer.Load(); notify != nil {
		(*notify)()
	}
}

func operationIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	operationID, ok := ctx.Value(operationContextKey{}).(uuid.UUID)
	return operationID, ok && operationID != uuid.Nil
}

// WithOperation attaches the durable operation identity to provider request
// contexts.
func WithOperation(ctx context.Context, operationID uuid.UUID) context.Context {
	if operationID == uuid.Nil {
		return ctx
	}
	return context.WithValue(ctx, operationContextKey{}, operationID)
}

// MarkWaitingLimit records that the operation is waiting for provider
// admission. It is also the fallback for a running delivery whose request has
// not started yet.
func MarkWaitingLimit(operationID uuid.UUID) {
	mark(operationID, WaitingLimit)
}

// MarkWaitingResponseFor records an admitted provider request.
func MarkWaitingResponseFor(operationID uuid.UUID) {
	mark(operationID, WaitingResponse)
}

func mark(operationID uuid.UUID, state State) {
	if operationID == uuid.Nil {
		return
	}
	if current, ok := states.Load(operationID); ok && current == state {
		return
	}
	states.Store(operationID, state)
	notifyChange()
}

// CurrentState reports the current provider wait for one operation, if known.
func CurrentState(operationID uuid.UUID) (State, bool) {
	value, ok := states.Load(operationID)
	if !ok {
		return "", false
	}
	state, ok := value.(State)
	return state, ok
}

// Clear drops a settled operation. The in-memory map is process-local, so a
// restart naturally starts empty.
func Clear(operationID uuid.UUID) {
	if operationID == uuid.Nil {
		return
	}
	if _, ok := states.LoadAndDelete(operationID); ok {
		notifyChange()
	}
}

type observingTransport struct {
	base http.RoundTripper
}

// ObserveTransport wraps the innermost transport of a provider client. Marking
// here means pool admission and request pacing have already completed.
func ObserveTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return observingTransport{base: base}
}

func (transport observingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	operationID, tracked := operationIDFromContext(request.Context())
	if !tracked {
		return transport.base.RoundTrip(request)
	}
	MarkWaitingResponseFor(operationID)
	response, err := transport.base.RoundTrip(request)
	if err != nil || response == nil || response.Body == nil {
		MarkWaitingLimit(operationID)
		return response, err
	}
	response.Body = &observingBody{ReadCloser: response.Body, operationID: operationID}
	return response, err
}

// observingBody returns the operation to the admission wait as soon as this
// response is consumed, so a following page or request can be reported as
// waiting_limit until its own transport admission.
type observingBody struct {
	io.ReadCloser
	operationID uuid.UUID
	once        sync.Once
}

func (body *observingBody) Read(data []byte) (int, error) {
	count, err := body.ReadCloser.Read(data)
	if err != nil {
		body.complete()
	}
	return count, err
}

func (body *observingBody) Close() error {
	err := body.ReadCloser.Close()
	body.complete()
	return err
}

func (body *observingBody) complete() {
	body.once.Do(func() { MarkWaitingLimit(body.operationID) })
}
