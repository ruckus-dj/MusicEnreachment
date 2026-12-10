package persistence

// Keep the parent visibility test identical for the matching row and for its
// attributed dependency. A superseded evaluation does not own a current error.
const currentMatchingFailureSuperseded = `EXISTS (
	SELECT 1 FROM matching_run_target old_target
	JOIN matching_run old_run ON old_run.id=old_target.run_id
	JOIN incoming_matching_generation generation ON generation.group_id=old_target.group_id
	JOIN matching_run_target new_target ON new_target.run_id=generation.current_run_id
		AND new_target.group_id=old_target.group_id
	JOIN matching_run new_run ON new_run.id=new_target.run_id
	JOIN operation new_op ON new_op.id=new_run.operation_id
	WHERE old_run.operation_id=? AND old_run.fence_version=2
		AND new_run.quiesced_at IS NULL AND new_op.stage<>'stale'
		AND new_target.target_generation>old_target.target_generation
)`

const currentMusicBrainzFailureVisible = `NOT (op.state='failed'
		AND op.kind IN ('provider_artist_lookup','provider_release_lookup','provider_recording_lookup',
			'provider_artist_search','provider_release_search','provider_recording_search','provider_artist_release_browse')
		AND EXISTS (
			SELECT 1 FROM provider_source source
			JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
			WHERE source.id=op.provider_source_id AND (` +
	currentMusicBrainzFailureOwnedByMatching + ` OR ` + currentMusicBrainzExactFailureSuperseded + `)
		))`

// The timestamp proves which failure was attributed. A reused provider
// operation may since have failed again; that later attempt is not covered.
// When the parent retries, the previous failure stays covered once the parent
// has registered a newer pending or successful dependency for the same work.
const currentMusicBrainzFailureOwnedByMatching = `EXISTS (
	SELECT 1 FROM matching_provider_dependency dependency
	JOIN matching_run run ON run.id=dependency.parent_run_id
	JOIN operation parent ON parent.id=run.operation_id
	WHERE dependency.request_id=op.id AND dependency.terminal_outcome='failed'
		AND run.quiesced_at IS NULL AND parent.kind='matching_evaluation_v1'
		AND dependency.parent_failure_at IS NOT NULL
		AND GREATEST(dependency.settled_at,op.finished_at)<=dependency.parent_failure_at
		AND (
			(parent.state='failed' AND parent.finished_at=dependency.parent_failure_at
				AND NOT ` + currentMatchingFailureSuperseded + `)
			OR EXISTS (
				SELECT 1 FROM matching_provider_dependency replacement
				JOIN operation successor ON successor.id=replacement.request_id
				WHERE replacement.parent_run_id=run.id AND replacement.cache_key=dependency.cache_key
					AND successor.kind=op.kind AND successor.provider_cache_key=op.provider_cache_key
					AND successor.provider_source_id=op.provider_source_id
					AND successor.provider_configuration_identity=op.provider_configuration_identity
					AND successor.created_at>dependency.parent_failure_at
					AND ((replacement.terminal_outcome IS NULL AND successor.state IN ('queued','running'))
						OR (replacement.terminal_outcome='succeeded' AND successor.state='succeeded'))
			)
		)
)`

// A reservation's generation and an old found payload are not evidence of
// recovery. Direct equal-content successes advance last_successful_check_at
// without changing fetched_at. A newer operation reusing the old cache does
// not prove any fresh response either.
const currentMusicBrainzExactFailureSuperseded = `(
		op.kind IN ('provider_artist_lookup','provider_release_lookup','provider_recording_lookup')
		AND NOT op.provider_explicit_refresh
		AND (op.input_snapshot->'rematch_candidate') IS DISTINCT FROM 'true'::jsonb
		AND source.configuration_identity=op.provider_configuration_identity
		AND EXISTS (
			SELECT 1 FROM app_setting config
			WHERE config.setting_name='musicbrainz_config_identity'
				AND config.setting_value=op.provider_configuration_identity
		)
		AND op.provider_cache_key=(replace(substr(op.kind,10),'_lookup','-lookup:') ||
			split_part(op.provider_cache_key,':',2))
		AND split_part(op.provider_cache_key,':',2) ~ ` + currentOperationIDPattern + `
		AND split_part(op.provider_cache_key,':',2)<>'00000000-0000-0000-0000-000000000000'
		AND (EXISTS (
			SELECT 1 FROM provider_response_cache cache
			LEFT JOIN provider_source_entity entity ON entity.provider_source_id=cache.provider_source_id
				AND entity.entity_kind=split_part(cache.cache_key,'-lookup:',1)
				AND entity.provider_key=split_part(cache.cache_key,':',2)
			WHERE cache.provider_source_id=source.id AND cache.provider_id=source.provider_id
				AND cache.cache_key=op.provider_cache_key
				AND cache.accepted_configuration_identity=op.provider_configuration_identity
				AND cache.accepted_generation IS NOT NULL AND cache.payload IS NOT NULL
				AND GREATEST(cache.fetched_at,entity.last_successful_check_at)>op.finished_at
		) OR EXISTS (
			SELECT 1 FROM operation successor
			WHERE successor.kind=op.kind AND successor.provider_source_id=op.provider_source_id
				AND successor.provider_configuration_identity=op.provider_configuration_identity
				AND successor.provider_cache_key=op.provider_cache_key
				AND (successor.input_snapshot->'rematch_candidate') IS DISTINCT FROM 'true'::jsonb
				AND successor.created_at>op.created_at
				AND (successor.state IN ('queued','running')
					OR (successor.state='failed' AND successor.finished_at>op.finished_at))
		))
)`
