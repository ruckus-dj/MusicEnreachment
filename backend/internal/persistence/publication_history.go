package persistence

// Recovery owners can outlive terminal delivery. In particular workspaces,
// endpoint reservations and lyrics intents do not all have operation FKs.
// Permits and cover inputs are protected through their parent attempt.
// The album local_operation_id is generated from apply_operation_id.
// A generation receipt can stand alone only for the exact settled attempt.
const publicationHistoryDeletionAllowedSQL = `
	NOT EXISTS (SELECT 1 FROM track_publication_attempt WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM publication_install_endpoint WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM publication_workspace WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM publication_source_hold WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM publication_source_cleanup_request WHERE originating_operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait WHERE hold_operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM source_cleanup_item WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM source_cleanup_owner WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM source_cleanup_recovery_state WHERE original_operation_id=operation.id OR returned_recovery_operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM source_cleanup_explicit_retry WHERE original_operation_id=operation.id OR recovery_operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM source_cleanup_explicit_retry_resolution WHERE recovery_operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM matching_local_recheck_publication WHERE operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=operation.id)
	AND NOT EXISTS (SELECT 1 FROM publication_lyrics_lookup WHERE operation_id=operation.id AND state IN ('queued','running'))
	AND NOT EXISTS (SELECT 1 FROM publication_result_receipt r WHERE r.operation_id=operation.id
		AND (operation.kind<>'publish_track_v1' OR operation.state<>'succeeded' OR operation.attempt<>r.application_attempt))`
