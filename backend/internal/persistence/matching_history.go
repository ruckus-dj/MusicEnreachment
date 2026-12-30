package persistence

const matchingArtistIntentSQL = `acquisition.intent_version=2`
const matchingFallbackIntentSQL = `acquisition.intent_version=3`
const matchingAutomaticIntentsSQL = `(` + matchingArtistIntentSQL + ` OR ` + matchingFallbackIntentSQL + `)`

// Runs own acquisition evidence. Waiting policy (including a succeeded
// manual_review handoff), retryable failures and unconsumed jobs still need
// their delivery authority. Automatic fallback graphs have their own age, scan and
// River checks in retireAutomaticFallbackProof.
const matchingHistoryDeletionAllowedSQL = `
	NOT EXISTS (SELECT FROM matching_apply_request request
		WHERE request.recheck_job_id IS NOT NULL AND operation.id IN (request.apply_operation_id, request.parent_run_id))
	AND
	NOT EXISTS (SELECT FROM matching_run run WHERE run.operation_id=operation.id AND (
		operation.state<>'succeeded' OR run.state<>'succeeded' OR run.active_river_job_id IS NOT NULL
		OR EXISTS (SELECT FROM matching_acquisition acquisition WHERE acquisition.run_id=run.id AND ` + matchingFallbackIntentSQL + `)
		OR EXISTS (SELECT FROM matching_delivery WHERE run_id=run.id AND consumed_at IS NULL)
		OR EXISTS (SELECT FROM matching_provider_dependency WHERE parent_run_id=run.id AND terminal_outcome IS NULL)
	))
	-- Recovery can still request an album using the live Local apply snapshot.
	AND NOT EXISTS (SELECT FROM matching_local_recheck recheck
		WHERE recheck.local_apply_operation_id=operation.id AND recheck.state='waiting')
	AND NOT EXISTS (SELECT FROM matching_apply_request request
		LEFT JOIN matching_apply_receipt receipt USING (apply_operation_id,group_id)
		LEFT JOIN matching_acquisition acquisition ON acquisition.run_id=request.parent_run_id
		WHERE request.apply_operation_id=operation.id AND (
			operation.state<>'succeeded' OR receipt.apply_operation_id IS NULL OR ` + matchingFallbackIntentSQL + `
		))
	AND NOT EXISTS (SELECT FROM matching_provider_dependency dependency
		JOIN matching_run run ON run.id=dependency.parent_run_id
		LEFT JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
		WHERE dependency.request_id=operation.id AND (
			operation.state<>'succeeded' OR dependency.terminal_outcome IS DISTINCT FROM 'succeeded'
			OR run.state<>'succeeded' OR ` + matchingFallbackIntentSQL + `
		))
	AND NOT EXISTS (SELECT FROM manual_matching_admission admission
		LEFT JOIN manual_matching_lookup_seal seal USING(request_id,lookup_operation_id)
		WHERE admission.lookup_operation_id=operation.id AND seal.sealed_at IS NULL)
	AND NOT EXISTS (SELECT FROM matching_fallback_request_registration WHERE request_id=operation.id)
	AND NOT EXISTS (SELECT FROM matching_fallback_search_receipt WHERE request_id=operation.id)`
