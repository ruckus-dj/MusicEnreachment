package deliverydiagnostic

import (
	"encoding/json"
	"time"
)

type diagnosticFields map[string]json.RawMessage

// DecodeOutput reads safe facts from River's metadata output for the exact
// execution. A corrupt optional field does not discard independent facts.
// Callers must verify Object against the job before using it.
func DecodeOutput(raw json.RawMessage, attemptedAt time.Time, actualAttempt int) (DeliveryOutput, bool) {
	var fields diagnosticFields
	if attemptedAt.IsZero() || actualAttempt < 1 || json.Unmarshal(raw, &fields) != nil {
		return DeliveryOutput{}, false
	}
	start := diagnosticField[time.Time](fields, "delivery_attempted_at")
	attempt := diagnosticField[int](fields, "delivery_attempt")
	if !start.Equal(attemptedAt) || attempt != actualAttempt {
		return DeliveryOutput{}, false
	}
	facts := decodeDiagnosticCause(fields)
	if cleanup := diagnosticField[diagnosticFields](fields, cleanupWireKey); cleanup != nil {
		secondary := decodeDiagnosticCause(cleanup).Safe()
		if secondary != (Facts{}) {
			facts.Cleanup = &secondary
		}
	}
	facts = safeOutcome(facts)
	return DeliveryOutput{
		Facts: facts, AttemptedAt: start, Attempt: attempt,
		Cancelled: diagnosticField[bool](fields, "delivery_cancelled"),
		Failed:    diagnosticField[bool](fields, "delivery_failed"),
		Object:    diagnosticField[*WorkObject](fields, "delivery_object"),
	}, true
}

func diagnosticField[T any](fields diagnosticFields, key string) T {
	var value T
	if raw, ok := fields[key]; ok && json.Unmarshal(raw, &value) == nil {
		return value
	}
	var zero T
	return zero
}
