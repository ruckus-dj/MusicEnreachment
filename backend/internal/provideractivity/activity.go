// Package provideractivity tracks the in-process, read-only wait stage of
// durable provider operations. It is a dashboard signal, never a work queue.
package provideractivity

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Stage is the confirmed step a provider delivery is currently performing.
// It is reported only after the delivery has entered that step; an unknown
// state is reported as no state rather than guessed.
type Stage string

const (
	// StageReadingCache means the delivery is reading current state or a
	// provider cache before any HTTP admission.
	StageReadingCache Stage = "reading_cache"
	// StageWaitingHTTPSlot means the delivery is admitted by its provider but
	// waiting for a shared concurrency permit.
	StageWaitingHTTPSlot Stage = "waiting_http_slot"
	// StageWaitingRateLimit means an enabled rate limiter, pacing interval or
	// server-directed cooldown is delaying the request.
	StageWaitingRateLimit Stage = "waiting_rate_limit"
	// StageHTTPRequest means a provider HTTP request was admitted and is in
	// flight or its response is being read.
	StageHTTPRequest Stage = "http_request"
	// StageProcessingResponse means the response has been read and the
	// delivery is parsing or validating it.
	StageProcessingResponse Stage = "processing_response"
	// StageSavingResult means the parsed result is being persisted.
	StageSavingResult Stage = "saving_result"
	// StageDeferredRetry means the delivery scheduled a known retry time.
	StageDeferredRetry Stage = "deferred_retry"
)

// Delivery is the identity of one durable provider worker attempt.
type Delivery struct {
	OperationID    uuid.UUID
	RiverJobID     int64
	Attempt        int
	ExecutionEpoch int64 // River can reuse its attempt number after a snooze.
}

func (delivery Delivery) valid() bool {
	return delivery.OperationID != uuid.Nil && delivery.RiverJobID > 0
}

// Snapshot is the current stage of one delivery. RetryAt is the intended
// schedule while handing the delivery back; readers use the committed job
// schedule to display a retry after the worker returns.
type Snapshot struct {
	Stage    Stage
	Delivery Delivery
	RetryAt  *time.Time
}

type deliveryContextKey struct{}

var (
	states   sync.Map // map[Delivery]Snapshot
	observer atomic.Pointer[func()]
)

// SetObserver installs a wake-up for actual stage transitions. The observer
// must be cheap; coalescing belongs to the receiver.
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

// WithDelivery attaches the full per-attempt delivery identity.
func WithDelivery(ctx context.Context, delivery Delivery) context.Context {
	if !delivery.valid() {
		return ctx
	}
	return context.WithValue(ctx, deliveryContextKey{}, delivery)
}

// DeliveryFromContext reports the delivery attached to a request context.
func DeliveryFromContext(ctx context.Context) (Delivery, bool) {
	if delivery, ok := ctx.Value(deliveryContextKey{}).(Delivery); ok && delivery.valid() {
		return delivery, true
	}
	return Delivery{}, false
}

// MarkStage records the stage of the delivery attached to ctx. It is a no-op
// when ctx carries no delivery, so generic transports can call it freely.
func MarkStage(ctx context.Context, stage Stage) {
	if delivery, ok := DeliveryFromContext(ctx); ok {
		mark(delivery, stage, nil)
	}
}

// ObserveWait records a confirmed wait and returns a callback for its measured
// duration. It never logs the underlying provider error or request.
func ObserveWait(ctx context.Context, stage Stage) func(error) {
	delivery, tracked := DeliveryFromContext(ctx)
	if !tracked {
		return func(error) {}
	}
	mark(delivery, stage, nil)
	started := time.Now()
	return func(err error) {
		reason := "admitted"
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			reason = "wait_deadline"
		case errors.Is(err, context.Canceled):
			reason = "cancelled"
		case err != nil:
			reason = "wait_failed"
		}
		slog.DebugContext(ctx, "provider wait completed", "operation_id", delivery.OperationID,
			"job_id", delivery.RiverJobID, "attempt", delivery.Attempt, "execution_epoch", delivery.ExecutionEpoch, "stage", stage,
			"reason", reason, "duration_ms", time.Since(started).Milliseconds())
	}
}

// MarkStageForDelivery opens tracking once the delivery owns this execution.
func MarkStageForDelivery(delivery Delivery, stage Stage) {
	if !delivery.valid() || stage == "" {
		return
	}
	if _, exists := states.LoadOrStore(delivery, Snapshot{Stage: stage, Delivery: delivery}); !exists {
		notifyChange()
	}
}

// MarkDeferredRetry records the intended retry time for the delivery in ctx.
func MarkDeferredRetry(ctx context.Context, until time.Time) {
	delivery, ok := DeliveryFromContext(ctx)
	if !ok {
		return
	}
	retryAt := until
	mark(delivery, StageDeferredRetry, &retryAt)
}

func mark(delivery Delivery, stage Stage, retryAt *time.Time) {
	if !delivery.valid() || stage == "" {
		return
	}
	for {
		current, ok := states.Load(delivery)
		if !ok {
			// A late HTTP callback must not recreate a completed delivery.
			return
		}
		existing := current.(Snapshot)
		if existing.Stage == stage && sameRetryAt(existing.RetryAt, retryAt) {
			return
		}
		if states.CompareAndSwap(delivery, existing, Snapshot{Stage: stage, Delivery: delivery, RetryAt: retryAt}) {
			notifyChange()
			return
		}
	}
}

func sameRetryAt(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

// Current reports the stage of this exact delivery, if known.
func Current(delivery Delivery) (Snapshot, bool) {
	value, ok := states.Load(delivery)
	if !ok {
		return Snapshot{}, false
	}
	snapshot, ok := value.(Snapshot)
	return snapshot, ok
}

// CurrentStage reports just the current stage of one delivery.
func CurrentStage(delivery Delivery) (Stage, bool) {
	snapshot, ok := Current(delivery)
	return snapshot.Stage, ok
}

// ClearDelivery drops the operation stage only when the caller still owns it.
func ClearDelivery(delivery Delivery) {
	if !delivery.valid() {
		return
	}
	if _, loaded := states.LoadAndDelete(delivery); loaded {
		notifyChange()
	}
}

type observingTransport struct {
	base http.RoundTripper
}

// ObserveTransport wraps the innermost transport of a provider client. Marking
// here means pool admission, pacing and rate limiting have already completed.
func ObserveTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return observingTransport{base: base}
}

func (transport observingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	delivery, tracked := DeliveryFromContext(request.Context())
	if !tracked {
		return transport.base.RoundTrip(request)
	}
	mark(delivery, StageHTTPRequest, nil)
	response, err := transport.base.RoundTrip(request)
	if response == nil {
		return response, err
	}
	if response.Body == nil {
		mark(delivery, StageProcessingResponse, nil)
		return response, err
	}
	response.Body = &observingBody{ReadCloser: response.Body, delivery: delivery}
	return response, err
}

// observingBody reports response processing as soon as this response is
// consumed, so a following page or request is not mistaken for the current one.
type observingBody struct {
	io.ReadCloser
	delivery Delivery
	once     sync.Once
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
	body.once.Do(func() { mark(body.delivery, StageProcessingResponse, nil) })
}
