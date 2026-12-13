// Package deliverydiagnostic carries a safe, already-settled domain failure
// from a service back to its delivery boundary without changing delivery control.
package deliverydiagnostic

import (
	"context"
	"sync/atomic"
)

// Outcome contains the safe facts about a durably settled failure.
type Outcome = Facts

// NewOutcome canonicalizes unknown reasons and validates the HTTP status
// independently of the reason.
func NewOutcome(reason string, status int) Outcome {
	return safeOutcome(Outcome{Reason: reason, HTTPStatus: status})
}

func safeOutcome(outcome Outcome) Outcome {
	outcome = outcome.Safe()
	if outcome.Reason == "" {
		outcome.Reason = "reason_unknown"
	}
	return outcome
}

type carrierKey struct{}

type failureReport struct {
	outcome Outcome
	storage failureStorage
}

type failureStorage uint8

const (
	failureUnsaved failureStorage = iota
	failureInOperation
	failureInRiver
)

type carrier struct {
	outcome atomic.Pointer[failureReport]
	stage   atomic.Pointer[Stage]
}

// WithOutcome allocates an isolated outcome for one execution of one delivery.
// Derived contexts can report it regardless of whether a live stage is tracked.
func WithOutcome(ctx context.Context) (context.Context, func() (Outcome, bool)) {
	state := &carrier{}
	return context.WithValue(ctx, carrierKey{}, state), func() (Outcome, bool) {
		if report := state.outcome.Load(); report != nil {
			return report.outcome.Safe(), true
		}
		return Outcome{}, false
	}
}

// ReportFailure reports the first fenced, durably-settled failure in a delivery.
// It retains no original error, response body, URL or unbounded details.
func ReportFailure(ctx context.Context, outcome Outcome) {
	reportFailure(ctx, outcome, failureUnsaved)
}

// ReportCommittedFailure reports an outcome whose diagnostic was committed
// atomically with the business failure, avoiding a second persistence step.
func ReportCommittedFailure(ctx context.Context, outcome Outcome) {
	reportFailure(ctx, outcome, failureInOperation)
}

// ReportCommittedRiverFailure is the detached equivalent of
// ReportCommittedFailure. Middleware must not replace the exact River output
// that was already committed by the owner.
func ReportCommittedRiverFailure(ctx context.Context, outcome Outcome) {
	reportFailure(ctx, outcome, failureInRiver)
}

func FailureWasPersisted(ctx context.Context) bool {
	return failureStorageFromContext(ctx) != failureUnsaved
}

func RiverFailureWasPersisted(ctx context.Context) bool {
	return failureStorageFromContext(ctx) == failureInRiver
}

func failureStorageFromContext(ctx context.Context) failureStorage {
	if state, ok := ctx.Value(carrierKey{}).(*carrier); ok {
		if report := state.outcome.Load(); report != nil {
			return report.storage
		}
	}
	return failureUnsaved
}

func reportFailure(ctx context.Context, outcome Outcome, storage failureStorage) {
	if state, ok := ctx.Value(carrierKey{}).(*carrier); ok {
		safe := safeOutcome(outcome)
		if safe.Stage == "" {
			safe.Stage = LastStage(ctx)
		}
		state.outcome.CompareAndSwap(nil, &failureReport{outcome: safe, storage: storage})
	}
}

// ConfirmStage records the last step this delivery actually entered. It does
// not report a live stage, and explicit failure-site facts take precedence.
func ConfirmStage(ctx context.Context, stage Stage) {
	if state, ok := ctx.Value(carrierKey{}).(*carrier); ok {
		if safe := (Facts{Stage: stage}).safeCause().Stage; safe != "" {
			state.stage.Store(&safe)
		}
	}
}

func LastStage(ctx context.Context) Stage {
	if state, ok := ctx.Value(carrierKey{}).(*carrier); ok {
		if stage := state.stage.Load(); stage != nil {
			return *stage
		}
	}
	return ""
}

// KnownReason reports whether reason is safe to persist or log.
func KnownReason(reason string) bool {
	switch reason {
	case "cancelled", "deadline_exceeded", "database_error", "database_contention", "filesystem_error", "network_error", "worker_panic",
		"provider_cooldown", "provider_unavailable", "admission_deadline", "http_slot_deadline", "rate_limit_deadline",
		"http_deadline", "http_status", "inputs_changed", "resource_busy", "dependency_pending",
		"provider_result_missing", "provider_result_replaced", "invalid_response", "empty_response",
		"retry_window_expired", "invalid_command", "invalid_input", "encode_failed",
		"reason_unknown", ReasonPermissionDenied, ReasonFileWitnessUnavailable:
		return true
	default:
		return false
	}
}
