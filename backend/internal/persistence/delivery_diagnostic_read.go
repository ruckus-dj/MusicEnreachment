package persistence

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

// DeliveryDiagnostic is the safe detail of the evidence selected by a read
// model. The reason and HTTP status stay in the existing top-level fields.
type DeliveryDiagnostic struct {
	Reference      string
	Action         deliverydiagnostic.Action
	Stage          deliverydiagnostic.Stage
	OSCode         int
	SQLState       string
	DatabaseAction deliverydiagnostic.DatabaseAction
	Role           deliverydiagnostic.Role
	Impact         deliverydiagnostic.Impact
	RetryCondition deliverydiagnostic.RetryCondition
	NextStep       deliverydiagnostic.NextStep
	DurationMS     *int
	DurationBasis  deliverydiagnostic.DurationBasis
	Cleanup        *deliverydiagnostic.Facts
}

// This private projection never leaves persistence. SQL supplies the winning
// execution identity independently of the untrusted output fields.
type deliveryDiagnosticEvidence struct {
	JobID       int64           `json:"job_id"`
	Attempt     int             `json:"attempt"`
	AttemptedAt time.Time       `json:"attempted_at"`
	Output      json.RawMessage `json:"output"`
}

func (evidence *deliveryDiagnosticEvidence) decode() (*DeliveryDiagnostic, deliverydiagnostic.DeliveryOutput) {
	if evidence == nil {
		return nil, deliverydiagnostic.DeliveryOutput{}
	}
	stamp := deliverydiagnostic.ExecutionStamp{
		JobID: evidence.JobID, Attempt: evidence.Attempt, AttemptedAt: evidence.AttemptedAt,
	}
	if !stamp.Valid() {
		return nil, deliverydiagnostic.DeliveryOutput{}
	}
	output, ok := deliverydiagnostic.DecodeOutput(evidence.Output, stamp.AttemptedAt, stamp.Attempt)
	if !ok {
		return nil, deliverydiagnostic.DeliveryOutput{}
	}
	return &DeliveryDiagnostic{
		Reference: stamp.Reference(), Action: output.Action, Stage: output.Stage,
		OSCode: output.OSCode, SQLState: output.SQLState, DatabaseAction: output.DatabaseAction,
		Role: output.Role, Impact: output.Impact, RetryCondition: output.RetryCondition,
		NextStep: output.NextStep, DurationMS: output.DurationMS,
		DurationBasis: output.DurationBasis, Cleanup: output.Cleanup,
	}, output
}

func deliveryHTTPStatusPointer(status int) *int {
	if status == 0 {
		return nil
	}
	return &status
}

// Project only named, individually bounded scalars. Never select whole facts,
// River metadata, job arguments, errors, or arbitrary nested JSON into Go.
// The shared decoder checks values again before constructing the typed detail.
func deliveryDiagnosticEvidenceSQL(facts, jobID, attempt, attemptedAt, outputAttemptedAt string) string {
	cleanup := facts + "->'delivery_cleanup'"
	return `jsonb_build_object(
		'job_id', ` + jobID + `, 'attempt', ` + attempt + `, 'attempted_at', ` + attemptedAt + `,
		'output', jsonb_build_object(
			'delivery_attempt', ` + attempt + `,
			'delivery_attempted_at', ` + outputAttemptedAt + `,
			'delivery_cleanup', CASE WHEN jsonb_typeof(` + cleanup + `)='object'
				THEN jsonb_build_object(` + deliveryDiagnosticFieldsSQL(cleanup) + `) END,
			` + deliveryDiagnosticFieldsSQL(facts) + `
		)
	)`
}

func deliveryDiagnosticFieldsSQL(facts string) string {
	scalar := func(key, kind, bound string) string {
		value := facts + "->'" + key + "'"
		text := facts + "->>'" + key + "'"
		return "CASE WHEN jsonb_typeof(" + value + ")='" + kind + "' AND octet_length(" + text + ")<=" + bound + " THEN " + value + " END"
	}
	duration := facts + "->'delivery_duration_ms'"
	durationText := facts + "->>'delivery_duration_ms'"
	basis := facts + "->>'delivery_duration_basis'"
	// The guarded cast only receives at most ten decimal digits. The decoder
	// independently enforces the pair for this and other diagnostic readers.
	durationSQL := fmt.Sprintf(`CASE WHEN jsonb_typeof(%s)='number' AND %s ~ '^[0-9]{1,10}$'
		THEN CASE WHEN (%s)::bigint BETWEEN %d AND %d THEN %s END END`,
		duration, durationText, durationText, deliverydiagnostic.DurationMSMin, deliverydiagnostic.DurationMSMax, duration)
	basisSQL := fmt.Sprintf(`CASE WHEN %s IN ('%s','%s') THEN %s END`,
		basis, deliverydiagnostic.DurationBasisHTTPExchange, deliverydiagnostic.DurationBasisResponseBody, basis)
	return `'delivery_reason', ` + safeDeliveryReasonSQL("CASE WHEN jsonb_typeof("+facts+"->'delivery_reason')='string' AND octet_length("+facts+"->>'delivery_reason')<=64 THEN "+facts+"->>'delivery_reason' END") + `,
			'delivery_action', ` + scalar("delivery_action", "string", "64") + `,
			'delivery_stage', ` + scalar("delivery_stage", "string", "64") + `,
			'delivery_os_code', ` + scalar("delivery_os_code", "number", "4") + `,
			'delivery_sqlstate', ` + scalar("delivery_sqlstate", "string", "5") + `,
			'delivery_database_action', ` + scalar("delivery_database_action", "string", "64") + `,
			'delivery_role', ` + scalar("delivery_role", "string", "64") + `,
			'delivery_impact', ` + scalar("delivery_impact", "string", "64") + `,
			'delivery_retry_condition', ` + scalar("delivery_retry_condition", "string", "64") + `,
			'delivery_next_step', ` + scalar("delivery_next_step", "string", "64") + `,
			'delivery_duration_ms', ` + durationSQL + `,
			'delivery_duration_basis', ` + basisSQL + `,
			'delivery_http_status', ` + scalar("delivery_http_status", "number", "3")
}

func currentRiverDiagnosticEvidenceSQL(jobID string) string {
	return `CASE WHEN ` + currentDeliveryOutputMatches + ` THEN ` +
		deliveryDiagnosticEvidenceSQL("job.metadata->'output'", jobID, currentDeliveryRecordedAttempt,
			"job.attempted_at", "job.metadata->'output'->'delivery_attempted_at'") +
		` END`
}
