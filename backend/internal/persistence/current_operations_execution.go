package persistence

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

const currentOperationExecutionColumns = "execution.display_state, execution.retry_scheduled_at, execution.delivery_reason"

// Do not reuse the previous attempt's diagnostic when a snooze restores its
// attempt number. Match its timestamp and allow only exact reason codes.
const currentDeliveryReason = `CASE WHEN job.attempted_at=CASE
	WHEN pg_input_is_valid(job.metadata->'output'->>'delivery_attempted_at', 'timestamp with time zone')
	THEN (job.metadata->'output'->>'delivery_attempted_at')::timestamptz END
	THEN job.metadata->'output'->>'delivery_reason' END`

// currentOperationExecution projects dispatch facts, not workflow state. A
// matching wake can be registered before it becomes the run's current claimed
// job; only the fenced claim is execution. A track installation likewise must
// hold the publication claim for this River attempt, not its predecessor.
const currentOperationExecution = `
	LEFT JOIN river_job AS delivery ON op.kind<>'matching_evaluation_v1' AND delivery.id=op.river_job_id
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
		END
	LEFT JOIN track_publication_attempt AS publication_attempt ON op.kind='publish_track_v1'
		AND delivery.id IS NOT NULL AND publication_attempt.operation_id=op.id
		AND EXISTS (SELECT 1 FROM publication_namespace_state n WHERE n.singleton AND n.output_epoch=publication_attempt.epoch)
	LEFT JOIN publication_execution_claim AS publication_claim ON publication_attempt.operation_id=publication_claim.operation_id
		AND delivery.state='running' AND publication_claim.application_attempt=op.attempt
		AND publication_claim.river_job_id=delivery.id AND publication_claim.river_attempt=delivery.attempt
		AND publication_claim.epoch=publication_attempt.epoch AND publication_claim.state='executing'
	LEFT JOIN matching_run AS delivery_run ON op.kind='matching_evaluation_v1'
		AND op.state IN ('queued','running') AND delivery_run.operation_id=op.id
		AND delivery_run.quiesced_at IS NULL
	LEFT JOIN LATERAL (
		SELECT job.state, ` + currentDeliveryReason + ` AS reason,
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
	) AS matching_delivery ON true
	LEFT JOIN LATERAL (
		SELECT CASE WHEN ` + currentDeliveryRetry + ` THEN job.scheduled_at END AS retry_at,
			` + currentDeliveryReason + ` AS reason
		FROM (SELECT delivery.*) AS job
		WHERE job.state IN ('available','scheduled','retryable','discarded','cancelled')
	) AS delivery_retry ON (op.kind<>'publish_track_v1' OR publication_attempt.operation_id IS NOT NULL
		OR delivery.state IN ('discarded','cancelled'))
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
		-- Never expose arbitrary River metadata. Match complete codes only.
		CASE CASE
			WHEN matching_delivery.retry_at IS NOT NULL THEN matching_delivery.reason
			WHEN delivery.state IN ('discarded','cancelled') OR delivery_retry.retry_at IS NOT NULL
				THEN delivery_retry.reason
		END
			WHEN 'cancelled' THEN 'cancelled'
			WHEN 'deadline_exceeded' THEN 'deadline_exceeded'
			WHEN 'database_error' THEN 'database_error'
			WHEN 'filesystem_error' THEN 'filesystem_error'
			WHEN 'network_error' THEN 'network_error'
			WHEN 'worker_panic' THEN 'worker_panic'
			WHEN 'reason_unknown' THEN 'reason_unknown'
			ELSE CASE delivery.state
				WHEN 'cancelled' THEN 'cancelled'
				WHEN 'discarded' THEN 'reason_unknown'
			END
		END AS delivery_reason
	) AS execution`
