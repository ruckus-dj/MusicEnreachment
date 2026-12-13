// Package provideractivity tracks the in-process provider stage of
// background deliveries. It is a dashboard signal, never a work queue.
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

// Delivery is the identity of one worker attempt.
type Delivery struct {
	OperationID    uuid.UUID
	RiverJobID     int64
	Attempt        int
	ExecutionEpoch int64     // River can reuse its attempt number after a snooze.
	AttemptedAt    time.Time // River start for workers without a provider execution epoch.
}

func (delivery Delivery) valid() bool {
	return delivery.RiverJobID > 0 && (delivery.OperationID != uuid.Nil || !delivery.AttemptedAt.IsZero())
}

// JobDelivery identifies a River execution independently of an operation row.
func JobDelivery(jobID int64, attempt int, attemptedAt time.Time) Delivery {
	return Delivery{RiverJobID: jobID, Attempt: attempt, AttemptedAt: attemptedAt.UTC()}
}

// Snapshot is the current stage of one delivery. RetryAt is the intended
// schedule while handing the delivery back; readers use the committed job
// schedule to display a retry after the worker returns.
type Snapshot struct {
	Stage       Stage
	Delivery    Delivery
	RetryAt     *time.Time
	started     time.Time
	failedStage Stage
}

type deliveryContextKey struct{}

var (
	states   sync.Map // map[Delivery]*Snapshot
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
		mark(ctx, delivery, stage, nil)
	}
}

type waitObserverKey struct{}

// WithWaitObserver reports confirmed waits on this request, independently of
// delivery tracking. The observer runs synchronously when the wait ends.
func WithWaitObserver(ctx context.Context, observe func(Stage, time.Duration)) context.Context {
	return context.WithValue(ctx, waitObserverKey{}, observe)
}

// ObserveWait records a confirmed wait and returns a callback for its measured
// duration. It never logs the underlying provider error or request.
func ObserveWait(ctx context.Context, stage Stage) func(error) {
	delivery, tracked := DeliveryFromContext(ctx)
	observe, _ := ctx.Value(waitObserverKey{}).(func(Stage, time.Duration))
	if !tracked && observe == nil {
		return func(error) {}
	}
	started := time.Now()
	if !tracked {
		return func(error) { observe(stage, time.Since(started)) }
	}
	current := mark(ctx, delivery, stage, nil)
	return func(err error) {
		if observe != nil {
			observe(stage, time.Since(started))
		}
		reason := "admitted"
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			reason = "wait_deadline"
		case errors.Is(err, context.Canceled):
			reason = "cancelled"
		case err != nil:
			reason = "wait_failed"
		}
		// Once admitted, no wait is taking place. The next step could be a
		// different admission check, so don't assume we're on the wire yet.
		failed := Stage("")
		if err != nil {
			failed = stage
		}
		replaceStage(current, "", failed)
		logStage(ctx, delivery, stage, reason, started, 0)
	}
}

// MarkStageForDelivery opens tracking once the delivery owns this execution.
func MarkStageForDelivery(delivery Delivery, stage Stage) {
	if !delivery.valid() {
		return
	}
	executions.LoadOrStore(delivery, &atomic.Pointer[executionScope]{})
	if _, exists := states.LoadOrStore(delivery, &Snapshot{Stage: stage, Delivery: delivery, started: time.Now()}); !exists && stage != "" {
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
	mark(ctx, delivery, StageDeferredRetry, &retryAt)
}

func mark(ctx context.Context, delivery Delivery, stage Stage, retryAt *time.Time) *Snapshot {
	if !delivery.valid() || stage == "" {
		return nil
	}
	for {
		current, ok := states.Load(delivery)
		if !ok {
			// A late HTTP callback must not recreate a completed delivery.
			return nil
		}
		existing := current.(*Snapshot)
		next := &Snapshot{Stage: stage, Delivery: delivery, RetryAt: retryAt, started: time.Now()}
		if existing.Stage == stage && isLocalStage(stage) {
			return existing // Keep measuring across successive reads or parser steps.
		}
		if states.CompareAndSwap(delivery, existing, next) {
			if existing.Stage != stage || !sameRetryAt(existing.RetryAt, retryAt) {
				logLocalStageEnd(ctx, existing)
				notifyChange()
			}
			return next
		}
	}
}

// replaceStage is used by completion callbacks. They may only update the
// stage they opened, not a later request or an attempt that has completed.
func replaceStage(current *Snapshot, stage, failedStage Stage) {
	if current != nil && states.CompareAndSwap(current.Delivery, current,
		&Snapshot{Stage: stage, Delivery: current.Delivery, started: time.Now(), failedStage: failedStage}) {
		notifyChange()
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
	snapshot := value.(*Snapshot)
	return *snapshot, snapshot.Stage != ""
}

// CurrentStage reports just the current stage of one delivery.
func CurrentStage(delivery Delivery) (Stage, bool) {
	snapshot, ok := Current(delivery)
	return snapshot.Stage, ok
}

// FailedStage attributes the failure without presenting the step as active.
// It applies only until another stage starts.
func FailedStage(ctx context.Context) Stage {
	if delivery, ok := DeliveryFromContext(ctx); ok {
		snapshot, _ := Current(delivery)
		return snapshot.failedStage
	}
	return ""
}

// ClearDelivery drops the operation stage only when the caller still owns it.
func ClearDelivery(delivery Delivery) {
	if !delivery.valid() {
		return
	}
	activeExecution := false
	if execution, ok := executions.LoadAndDelete(delivery); ok {
		activeExecution = execution.(*atomic.Pointer[executionScope]).Swap(nil) != nil
	}
	activeProvider := false
	if value, loaded := states.LoadAndDelete(delivery); loaded && value.(*Snapshot).Stage != "" {
		logLocalStageEnd(context.Background(), value.(*Snapshot))
		activeProvider = true
	}
	if activeProvider || activeExecution {
		notifyChange()
	}
}

type observingTransport struct {
	base        http.RoundTripper
	logExchange bool
}

// ObserveTransport wraps the innermost transport of a provider client. Marking
// here means pool admission, pacing and rate limiting have already completed.
func ObserveTransport(base http.RoundTripper) http.RoundTripper {
	return observeTransport(base, true)
}

// ObserveTransportStages is for transports that emit their own HTTP timings.
func ObserveTransportStages(base http.RoundTripper) http.RoundTripper {
	return observeTransport(base, false)
}

func observeTransport(base http.RoundTripper, logExchange bool) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return observingTransport{base: base, logExchange: logExchange}
}

func (transport observingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	delivery, tracked := DeliveryFromContext(ctx)
	if !tracked {
		return transport.base.RoundTrip(request)
	}
	started := time.Now()
	current := mark(ctx, delivery, StageHTTPRequest, nil)
	response, err := transport.base.RoundTrip(request)
	status := 0
	if response != nil {
		status = response.StatusCode
	}
	complete := func(err error) {
		if transport.logExchange {
			logStage(ctx, delivery, StageHTTPRequest, exchangeReason(status, err), started, status)
		}
		if err == nil {
			replaceStage(current, StageProcessingResponse, "")
		} else {
			replaceStage(current, "", StageHTTPRequest)
		}
	}
	if response == nil || err != nil {
		complete(err)
		return response, err
	}
	if response.Body == nil {
		complete(nil)
		return response, err
	}
	response.Body = &observingBody{ReadCloser: response.Body, finish: complete}
	return response, err
}

func exchangeReason(status int, err error) string {
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "http_deadline"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case err != nil:
		return "network_failure"
	case status >= http.StatusBadRequest:
		return "http_status"
	default:
		return "http_complete"
	}
}

func logStage(ctx context.Context, delivery Delivery, stage Stage, reason string, started time.Time, status int) {
	logStageAt(ctx, slog.LevelDebug, delivery, stage, reason, started, status)
}

func logStageAt(ctx context.Context, level slog.Level, delivery Delivery, stage Stage, reason string, started time.Time, status int) {
	attrs := []any{"job_id", delivery.RiverJobID, "attempt", delivery.Attempt, "stage", stage,
		"reason", reason, "duration_ms", time.Since(started).Milliseconds()}
	if delivery.OperationID != uuid.Nil {
		attrs = append(attrs, "operation_id", delivery.OperationID, "execution_epoch", delivery.ExecutionEpoch)
	}
	if !delivery.AttemptedAt.IsZero() {
		attrs = append(attrs, "attempted_at", delivery.AttemptedAt)
	}
	if status != 0 {
		attrs = append(attrs, "http_status", status)
	}
	slog.Log(ctx, level, "background stage ended", attrs...)
}

func isLocalStage(stage Stage) bool {
	return stage == StageReadingCache || stage == StageProcessingResponse || stage == StageSavingResult
}

func logLocalStageEnd(ctx context.Context, snapshot *Snapshot) {
	if isLocalStage(snapshot.Stage) {
		logStage(ctx, snapshot.Delivery, snapshot.Stage, "stage_ended", snapshot.started, 0)
	}
}

// observingBody reports response processing as soon as this response is
// consumed, so a following page or request is not mistaken for the current one.
type observingBody struct {
	io.ReadCloser
	finish func(error)
	once   sync.Once
}

func (body *observingBody) Read(data []byte) (int, error) {
	count, err := body.ReadCloser.Read(data)
	if err != nil {
		cause := err
		if errors.Is(err, io.EOF) {
			cause = nil
		}
		body.once.Do(func() { body.finish(cause) })
	}
	return count, err
}

func (body *observingBody) Close() error {
	err := body.ReadCloser.Close()
	body.once.Do(func() { body.finish(err) })
	return err
}
