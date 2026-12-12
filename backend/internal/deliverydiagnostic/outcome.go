// Package deliverydiagnostic carries a safe, already-settled domain failure
// from a service back to its delivery boundary without changing delivery control.
package deliverydiagnostic

import (
	"context"
	"sync/atomic"
)

// Outcome contains only a known reason and an optional bounded HTTP status.
type Outcome struct {
	Reason     string
	HTTPStatus int
}

// NewOutcome canonicalizes unknown reasons and omits unrelated HTTP statuses.
func NewOutcome(reason string, status int) Outcome {
	if !KnownReason(reason) {
		reason = "reason_unknown"
	}
	if status < 100 || status > 599 ||
		reason != "http_status" && reason != "provider_result_missing" && reason != "provider_result_replaced" {
		status = 0
	}
	return Outcome{Reason: reason, HTTPStatus: status}
}

type carrierKey struct{}

// WithOutcome allocates an isolated outcome for one execution of one delivery.
// Derived contexts can report it regardless of whether a live stage is tracked.
func WithOutcome(ctx context.Context) (context.Context, func() (Outcome, bool)) {
	var carrier atomic.Pointer[Outcome]
	return context.WithValue(ctx, carrierKey{}, &carrier), func() (Outcome, bool) {
		if outcome := carrier.Load(); outcome != nil {
			return *outcome, true
		}
		return Outcome{}, false
	}
}

// ReportFailure reports the first fenced, durably-settled failure in a delivery.
// It retains no original error, response body, URL or unbounded details.
func ReportFailure(ctx context.Context, outcome Outcome) {
	if carrier, ok := ctx.Value(carrierKey{}).(*atomic.Pointer[Outcome]); ok {
		safe := NewOutcome(outcome.Reason, outcome.HTTPStatus)
		carrier.CompareAndSwap(nil, &safe)
	}
}

// KnownReason reports whether reason is safe to persist or log.
func KnownReason(reason string) bool {
	switch reason {
	case "cancelled", "deadline_exceeded", "database_error", "database_contention", "filesystem_error", "network_error", "worker_panic",
		"provider_cooldown", "provider_unavailable", "admission_deadline", "http_slot_deadline", "rate_limit_deadline",
		"http_deadline", "http_status", "inputs_changed", "resource_busy", "dependency_pending",
		"provider_result_missing", "provider_result_replaced", "invalid_response", "empty_response",
		"retry_window_expired", "reason_unknown":
		return true
	default:
		return false
	}
}
