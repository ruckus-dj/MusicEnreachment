package jobs

import (
	"encoding/json"
	"time"

	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

type diagnosticFields map[string]json.RawMessage

// River metadata is untrusted. A corrupt optional field must not discard
// independent, validated facts, but both execution identity fields are required.
func readDeliveryDiagnostic(job *rivertype.JobRow, actualAttempt int) (deliveryDiagnostic, bool) {
	var metadata struct {
		Output diagnosticFields `json:"output"`
	}
	if job.AttemptedAt == nil || job.AttemptedAt.IsZero() || actualAttempt < 1 ||
		json.Unmarshal(job.Metadata, &metadata) != nil {
		return deliveryDiagnostic{}, false
	}
	fields := metadata.Output
	start := diagnosticField[time.Time](fields, "delivery_attempted_at")
	attempt := diagnosticField[int](fields, "delivery_attempt")
	if !start.Equal(*job.AttemptedAt) || attempt != actualAttempt {
		return deliveryDiagnostic{}, false
	}
	facts := decodeDiagnosticCause(fields)
	if cleanup := diagnosticField[diagnosticFields](fields, "delivery_cleanup"); cleanup != nil {
		secondary := decodeDiagnosticCause(cleanup).Safe()
		if secondary != (deliverydiagnostic.Facts{}) {
			facts.Cleanup = &secondary
		}
	}
	facts = facts.Safe()
	if facts.Reason == "" {
		facts.Reason = "reason_unknown"
	}
	return deliveryDiagnostic{
		Facts: facts, AttemptedAt: start, Attempt: attempt,
		Cancelled: diagnosticField[bool](fields, "delivery_cancelled"),
		Failed:    diagnosticField[bool](fields, "delivery_failed"),
	}, true
}

func decodeDiagnosticCause(fields diagnosticFields) deliverydiagnostic.Facts {
	return deliverydiagnostic.Facts{
		Reason:         diagnosticField[string](fields, "delivery_reason"),
		Action:         diagnosticField[deliverydiagnostic.Action](fields, "delivery_action"),
		Stage:          diagnosticField[deliverydiagnostic.Stage](fields, "delivery_stage"),
		Role:           diagnosticField[deliverydiagnostic.Role](fields, "delivery_role"),
		HTTPStatus:     diagnosticField[int](fields, "delivery_http_status"),
		DatabaseAction: diagnosticField[deliverydiagnostic.DatabaseAction](fields, "delivery_database_action"),
		SQLState:       diagnosticField[string](fields, "delivery_sqlstate"),
		OSCode:         diagnosticField[int](fields, "delivery_os_code"),
		Impact:         diagnosticField[deliverydiagnostic.Impact](fields, "delivery_impact"),
		RetryCondition: diagnosticField[deliverydiagnostic.RetryCondition](fields, "delivery_retry_condition"),
		NextStep:       diagnosticField[deliverydiagnostic.NextStep](fields, "delivery_next_step"),
	}
}

func diagnosticField[T any](fields diagnosticFields, key string) T {
	var value T
	if raw, ok := fields[key]; ok && json.Unmarshal(raw, &value) == nil {
		return value
	}
	var zero T
	return zero
}
