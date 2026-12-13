package persistence

import (
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

var safeDeliveryReasonCases = func() string {
	var cases strings.Builder
	// The generator rejects codes outside the ASCII snake_case allowlist.
	for _, code := range deliverydiagnostic.KnownReasons() {
		cases.WriteString(" WHEN '" + code + "' THEN '" + code + "'")
	}
	return cases.String()
}()

// safeDeliveryReasonSQL is shared by the Operations list and the detached
// delivery projection. Never return free-form River output as a reason.
func safeDeliveryReasonSQL(reason string) string {
	return "CASE " + reason + safeDeliveryReasonCases + " END"
}

// River can mark a short retry or snooze available immediately, even though
// scheduled_at is still in the future. Initial scheduling is not retrying.
const currentDeliveryRetry = `(
	job.state='retryable'
	OR (job.state='scheduled' AND jsonb_exists(job.metadata, 'snoozes'))
	OR (job.state='available' AND job.scheduled_at>CURRENT_TIMESTAMP AND (
		jsonb_exists(job.metadata, 'snoozes')
		OR (job.errors[array_upper(job.errors, 1)]->>'attempt')=job.attempt::text
	))
)`

const currentOperationExecutionColumns = "execution.display_state, execution.retry_scheduled_at, execution.delivery_reason, execution.delivery_evidence"

// Do not reuse the previous attempt's diagnostic when a snooze restores its
// attempt number. Match its timestamp and allow only exact reason codes.
const currentDeliveryRecordedAttempt = `CASE
	WHEN jsonb_typeof(job.metadata->'output'->'delivery_attempt')='number'
	AND (job.metadata->'output'->>'delivery_attempt') ~ '^[1-9][0-9]{0,4}$'
	THEN (job.metadata->'output'->>'delivery_attempt')::integer END`

const currentDeliveryOutputMatches = `(job.attempted_at=CASE
	WHEN jsonb_typeof(job.metadata->'output'->'delivery_attempted_at')='string'
	AND octet_length(job.metadata->'output'->>'delivery_attempted_at')<=40
	AND pg_input_is_valid(job.metadata->'output'->>'delivery_attempted_at', 'timestamp with time zone')
	THEN (job.metadata->'output'->>'delivery_attempted_at')::timestamptz END
	AND ((` + currentDeliveryRecordedAttempt + `)=job.attempt OR (
		job.state IN ('available','scheduled') AND jsonb_exists(job.metadata, 'snoozes')
		AND (` + currentDeliveryRecordedAttempt + `)=job.attempt+1)))`

const currentDeliveryCancelledByWorker = `(` + currentDeliveryOutputMatches + `
	AND job.metadata @> '{"output":{"delivery_cancelled":true}}'::jsonb)`
const currentDeliveryFailedAcknowledged = `(job.state='completed' AND ` + currentDeliveryOutputMatches + `
	AND job.metadata @> '{"output":{"delivery_failed":true}}'::jsonb)`

const currentOperationDeliveryMatch = `op.kind<>'matching_evaluation_v1' AND delivery.id=op.river_job_id
		AND delivery.args->>'operation_id'=op.id::text
		AND CASE
			WHEN op.kind='publish_track_v1' THEN (delivery.kind='publish_track_v1' AND delivery.queue IN ('publication','publication-preparation'))
				OR (delivery.kind='prepare_publication_assets_v1' AND delivery.queue='provider-lrclib')
			WHEN op.kind IN ('install','activate','delete','move_tools_root') THEN delivery.kind='operation_v1'
			WHEN op.kind='scan_source' THEN delivery.kind='scan_source_v1'
			WHEN op.kind='analyze_source' THEN delivery.kind='analyze_source_v1'
			WHEN op.kind='cleanup_source_analysis_artifacts' THEN delivery.kind='cleanup_source_analysis_artifacts_v1'
			WHEN op.kind='refresh_genre_catalog_v1' THEN delivery.kind='genre_catalog_refresh_v1'
			WHEN left(op.kind,9)='provider_' THEN delivery.kind IN ('provider_fetch_v1','musicbrainz_ttl_fetch_v1','operation_v1')
			ELSE delivery.kind=op.kind
		END`

const currentMatchingTerminalDiagnosticMatch = `op.kind='matching_evaluation_v1' AND EXISTS (
	SELECT 1 FROM matching_delivery registered
	JOIN river_job matching_job ON matching_job.id=registered.river_job_id
		AND matching_job.queue='matching-local'
		AND matching_job.kind IN ('matching_evaluation_v1','matching_artist_calculation_v1','matching_fallback_calculation_v1')
		AND matching_job.args=jsonb_build_object('operation_id',op.id::text)
	WHERE registered.run_id=op.id AND registered.operation_attempt=op.attempt
		AND registered.river_job_id=op.river_job_id AND registered.consumed_at IS NOT NULL
)`

var currentMatchingDeliveryJoin = `
	LEFT JOIN matching_run AS delivery_run ON op.kind='matching_evaluation_v1'
		AND op.state IN ('queued','running') AND delivery_run.operation_id=op.id
		AND delivery_run.quiesced_at IS NULL
	LEFT JOIN LATERAL (
		SELECT job.id, job.state, ` + currentRiverDiagnosticEvidenceSQL("job.id") + ` AS evidence,
			CASE WHEN ` + currentDeliveryRetry + ` THEN job.scheduled_at END AS retry_at,
			COALESCE(job.state='running' AND job.attempt>0 AND delivery_run.state='running'
				AND job.id=op.river_job_id AND job.id=delivery_run.current_river_job_id
				AND job.id=delivery_run.active_river_job_id AND job.attempt=delivery_run.active_river_attempt
				AND delivery_run.active_execution_epoch=delivery_run.execution_epoch, false) AS executing
		FROM matching_delivery registered
		JOIN river_job job ON job.id=registered.river_job_id AND job.kind IN ('matching_evaluation_v1','matching_artist_calculation_v1','matching_fallback_calculation_v1')
			AND job.args->>'operation_id'=op.id::text
		WHERE registered.run_id=delivery_run.id AND registered.operation_attempt=op.attempt AND registered.consumed_at IS NULL
			AND job.state IN ('available','pending','scheduled','running','retryable')
			AND (job.id=delivery_run.current_river_job_id OR NOT EXISTS (
				SELECT 1 FROM matching_acquisition a WHERE a.run_id=delivery_run.id
						AND a.current_phase IN ('artist_current_calculation','fallback_current_wait','fallback_current_calculation')
			))
		ORDER BY executing DESC, (` + currentDeliveryRetry + `),
			job.scheduled_at,job.id LIMIT 1
	) AS matching_delivery ON true`

// currentOperationExecution projects dispatch facts, not workflow state. A
// matching wake can be registered before it becomes the run's current claimed
// job; only the fenced claim is execution. A track installation likewise must
// hold the publication claim for this River attempt, not its predecessor.
var currentOperationExecution = `
	LEFT JOIN river_job AS delivery ON ` + currentOperationDeliveryMatch + `
	LEFT JOIN track_publication_attempt AS publication_attempt ON op.kind='publish_track_v1'
		AND delivery.id IS NOT NULL AND publication_attempt.operation_id=op.id
		AND EXISTS (SELECT 1 FROM publication_namespace_state n WHERE n.singleton AND n.output_epoch=publication_attempt.epoch)
	LEFT JOIN publication_execution_claim AS publication_claim ON publication_attempt.operation_id=publication_claim.operation_id
		AND delivery.state='running' AND publication_claim.application_attempt=op.attempt
		AND publication_claim.river_job_id=delivery.id AND publication_claim.river_attempt=delivery.attempt
		AND publication_claim.epoch=publication_attempt.epoch AND publication_claim.state='executing'` + currentMatchingDeliveryJoin + `
	LEFT JOIN LATERAL (
		SELECT CASE WHEN ` + currentDeliveryRetry + ` THEN job.scheduled_at END AS retry_at
		FROM (SELECT delivery.*) AS job
		WHERE job.state IN ('available','scheduled','retryable','discarded','cancelled','completed')
	) AS delivery_retry ON (op.kind<>'publish_track_v1' OR publication_attempt.operation_id IS NOT NULL
		OR delivery.state IN ('discarded','cancelled'))
	LEFT JOIN operation_delivery_diagnostic AS diagnostic ON diagnostic.operation_id=op.id
		AND diagnostic.operation_attempt=op.attempt AND diagnostic.river_job_id=op.river_job_id
		AND (diagnostic.provider_execution_epoch IS NULL OR diagnostic.provider_execution_epoch=op.provider_execution_epoch)
		AND (
			((` + operationDiagnosticDeliveryMatch + `) AND diagnostic.river_attempted_at=delivery.attempted_at
				AND (diagnostic.river_attempt=delivery.attempt OR (delivery_retry.retry_at IS NOT NULL
					AND delivery.state IN ('available','scheduled') AND jsonb_exists(delivery.metadata, 'snoozes')
					AND diagnostic.river_attempt=delivery.attempt+1))
				AND (delivery.state='discarded' OR delivery_retry.retry_at IS NOT NULL
					OR (delivery.state='completed' AND diagnostic.business_failed)))
			-- A committed domain failure belongs to the current application
			-- attempt even when River redelivers for a no-work acknowledgement,
			-- or prunes the row. Retry-only observations still require the stamp.
			OR (op.state='failed' AND diagnostic.terminal_failure AND
				((` + operationDiagnosticDeliveryMatch + `) OR (` + currentMatchingTerminalDiagnosticMatch + `) OR (delivery.id IS NULL
					AND NOT EXISTS (SELECT 1 FROM river_job retained WHERE retained.id=op.river_job_id))))
		)
	CROSS JOIN LATERAL (
		SELECT CASE
			WHEN op.state NOT IN ('queued','running') THEN op.state
			WHEN matching_delivery.executing THEN 'running'
			WHEN matching_delivery.retry_at IS NOT NULL THEN 'waiting_retry'
			WHEN matching_delivery.state IS NOT NULL THEN 'queued'
			WHEN delivery_run.state='waiting_provider' AND EXISTS (
				SELECT 1 FROM matching_provider_dependency dependency
				WHERE dependency.parent_run_id=delivery_run.id AND dependency.terminal_outcome IS NULL
			) THEN 'waiting_dependency'
			WHEN (op.kind<>'publish_track_v1' OR publication_attempt.operation_id IS NOT NULL) THEN
				CASE
					WHEN delivery_retry.retry_at IS NOT NULL THEN 'waiting_retry'
					WHEN delivery.state IN ('available','pending','scheduled') THEN 'queued'
					WHEN delivery.state='running' AND delivery.attempt>0 THEN CASE
						WHEN op.kind<>'publish_track_v1' OR publication_claim.operation_id IS NOT NULL
							OR (delivery.kind='prepare_publication_assets_v1' AND delivery.queue='provider-lrclib'
								AND publication_attempt.phase='queued' AND publication_attempt.prepared_lyrics IS NULL)
						THEN 'running' ELSE 'queued' END
					WHEN op.state='queued' AND op.river_job_id IS NULL THEN 'queued'
					ELSE 'unconfirmed' END
			ELSE 'unconfirmed'
		END AS display_state,
		CASE WHEN op.state IN ('queued','running')
			THEN COALESCE(matching_delivery.retry_at, delivery_retry.retry_at) END AS retry_scheduled_at,
		-- River state alone can supply a reason, but not diagnostic evidence.
		CASE WHEN op.state<>'succeeded' THEN CASE
			WHEN delivery.state='cancelled' THEN 'cancelled'
			WHEN delivery.state='discarded' THEN 'reason_unknown'
		END END AS delivery_reason,
		CASE
			WHEN op.state='succeeded' THEN NULL
			WHEN matching_delivery.retry_at IS NOT NULL THEN matching_delivery.evidence
			WHEN diagnostic.operation_id IS NOT NULL AND (delivery.state IS DISTINCT FROM 'cancelled'
				OR (op.state='failed' AND diagnostic.terminal_failure)) THEN ` +
	deliveryDiagnosticEvidenceSQL("diagnostic.facts", "diagnostic.river_job_id", "diagnostic.river_attempt",
		"diagnostic.river_attempted_at", "diagnostic.river_attempted_at") + `
		END AS delivery_evidence
	) AS execution`
