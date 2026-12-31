package persistence

// currentArtworkIssuesSQL projects unresolved first-cover failures independently
// of the bounded, frozen scan summary. An issue keeps the same ID across retries;
// apply_operation_id identifies the selected failure's scan lineage.
//
// The attribution row does not store an edition or delivery. When River still
// has the dispatcher, use its delivery to identify the failed cover work;
// otherwise use a captured edition only when the retained attempts agree. An
// exact matching decision is a fallback when no captured attempt survives.
// Without either proof, keep the failure attached to its exact local release.
const currentArtworkIssuesSQL = `
WITH failures AS (
	SELECT album.apply_operation_id, release.id AS release_id,
		COALESCE((` + releaseMusicBrainzEditionQuery + `release.id), '00000000-0000-0000-0000-000000000000') AS edition_id,
		album.completed_at AS failed_at, album.artwork_failure_reason AS reason,
		planner.args->>'delivery' AS failed_delivery
	FROM scan_pipeline_album album
	JOIN local_release release ON release.id=album.artwork_failure_release_id
	LEFT JOIN river_job planner ON planner.id=album.job_id
		AND planner.kind='publication_auto_album_v1' AND planner.queue='` + PublicationAutoAlbumQueue + `'
		AND planner.args->>'apply_operation_id'=album.apply_operation_id::text
	WHERE album.failed AND album.completed_at IS NOT NULL
		AND album.artwork_failure_reason='` + string(ScanPipelineAutomaticAlbumCoverUnavailable) + `'
),
captured_failure_editions AS (
	SELECT failure.apply_operation_id,
		CASE WHEN failure.failed_delivery IS NOT NULL
			THEN (array_agg(job.args->>'edition_id' ORDER BY job.created_at DESC,job.id DESC))[1]
			WHEN min(job.args->>'edition_id')=max(job.args->>'edition_id') THEN min(job.args->>'edition_id')
		END AS edition_id
	FROM failures failure
	JOIN river_job job ON job.args->>'apply_operation_id'=failure.apply_operation_id::text
		AND job.kind='automatic_album_first_cover_v1' AND job.queue IN ` + automaticFirstCoverQueuesSQL + `
		AND job.args->>'release_id'=failure.release_id::text
		AND pg_input_is_valid(job.args->>'edition_id','uuid')
		AND job.created_at<=failure.failed_at
		AND (failure.failed_delivery IS NULL OR job.args->>'delivery'=failure.failed_delivery)
	GROUP BY failure.apply_operation_id,failure.failed_delivery
),
latest_failure AS (
	SELECT DISTINCT ON (failure.release_id)
		failure.apply_operation_id, failure.release_id, failure.edition_id, failure.failed_at, failure.reason
	FROM failures failure
	LEFT JOIN captured_failure_editions captured USING(apply_operation_id)
	LEFT JOIN LATERAL (
		SELECT lower(evaluation.evaluation_evidence #>> '{evaluation_decision,selected_release,provider_release_key}') AS edition_id
		FROM matching_apply_receipt receipt
		JOIN matching_apply_request request USING(apply_operation_id,group_id)
		JOIN incoming_match_evaluation evaluation ON evaluation.group_id=request.group_id
			AND evaluation.target_run_id=request.parent_run_id AND evaluation.evaluation_revision=request.evaluation_revision
		JOIN provider ON provider.id=evaluation.provider_id AND provider.code='musicbrainz'
		WHERE receipt.apply_operation_id=failure.apply_operation_id AND receipt.outcome='applied'
			AND evaluation.evaluation_evidence #>> '{evaluation_decision,outcome}'='unique'
			AND pg_input_is_valid(evaluation.evaluation_evidence #>> '{evaluation_decision,selected_release,provider_release_key}','uuid')
	) matched ON captured.apply_operation_id IS NULL
	WHERE COALESCE(captured.edition_id,matched.edition_id,failure.edition_id)=failure.edition_id
	ORDER BY failure.release_id, failure.failed_at DESC, failure.apply_operation_id DESC
)
SELECT md5('melo:current-artwork-issue:v1:' || issue.release_id::text)::uuid AS issue_id,
	issue.release_id, issue.failed_at, issue.reason, issue.apply_operation_id
FROM latest_failure issue
LEFT JOIN release_publication_cover cover ON cover.release_id=issue.release_id
-- Mirror the readiness proof in automaticAlbumCurrentCover. Keep transform
-- version and absence TTL in sync with PublicationCoverTransformVersion and
-- CoverArtArchiveFrontAbsentTTL.
LEFT JOIN publication_cover_derivative derivative ON derivative.original_sha256=cover.selected_sha256
	AND derivative.transform_version=1 AND derivative.state='` + PublicationCoverDerivativeReady + `'
LEFT JOIN cover_art_archive_release front ON front.release_mbid=CASE
	WHEN pg_input_is_valid(issue.edition_id,'uuid') THEN issue.edition_id::uuid END
LEFT JOIN cover_art_archive_image image ON image.release_mbid=front.release_mbid
	AND image.image_id=front.front_image_id AND image.original_mime=front.front_image_mime
CROSS JOIN LATERAL (
	SELECT issue.edition_id='00000000-0000-0000-0000-000000000000' OR (
		front.front_status='` + CoverArtArchiveFrontAbsent + `' AND front.front_absence_providers @> ` + enabledCoverProvidersSQL + ` AND front.front_error IS NULL
		AND front.front_checked_at > now() - interval '168 hours'
	) AS no_provider_front
) evidence
WHERE (
	CASE WHEN cover.selected_generation IS NULL THEN
		COALESCE(cover.mode,'automatic')='automatic' AND evidence.no_provider_front AND NOT EXISTS (
			SELECT 1 FROM release_track position
			JOIN track_source association ON association.track_id=position.track_id
			LEFT JOIN media_metadata_result result ON result.id=association.source_metadata_result_id
			WHERE position.release_id=issue.release_id AND (
				result.cover_error IS NOT NULL OR (result.cover_observed AND result.cover_data IS NOT NULL)
				OR (association.selected AND result.cover_observed IS DISTINCT FROM true)
			)
		)
	ELSE derivative.original_sha256 IS NOT NULL AND (
		cover.mode='manual' OR CASE WHEN front.front_status='` + CoverArtArchiveFrontPresent + `' THEN
			COALESCE(front.front_sha256,image.sha256)=cover.selected_sha256
		ELSE evidence.no_provider_front AND EXISTS (
			-- The JSON string fed to SHA-256 must match releaseCoverRankingFactsSHA256
			-- byte-for-byte, including key order, field casing and UUID ordering.
			SELECT 1 FROM (
				SELECT encode(sha256(convert_to('melo:automatic-first-cover-source-rank:v1:[' ||
					string_agg('{"ID":' || to_json(fact.id)::text || ',"SHA256":' || to_json(encode(fact.cover_sha256,'base64'))::text ||
						',"MIME":' || to_json(fact.cover_mime)::text || ',"Size":' || fact.cover_size_bytes::text || '}', ',' ORDER BY fact.id)
					|| ']', 'UTF8')), 'hex') AS digest,
					bool_or(fact.id::text=cover.automatic_source_cover->>'metadata_result_id'
						AND fact.cover_sha256=cover.selected_sha256 AND fact.cover_mime=cover.selected_mime) AS has_winner
				FROM (
					SELECT DISTINCT result.id,result.cover_sha256,result.cover_mime,result.cover_size_bytes
					FROM release_track position
					JOIN track_source association ON association.track_id=position.track_id
					JOIN media_metadata_result result ON result.id=association.source_metadata_result_id
					WHERE position.release_id=issue.release_id AND result.cover_observed
						AND result.cover_data IS NOT NULL AND octet_length(result.cover_data)>0
				) fact
			) ranking
			WHERE ranking.has_winner AND cover.automatic_source_cover=jsonb_build_object(
				'version',1,'edition_mbid',issue.edition_id,'selected_generation',cover.selected_generation,
				'metadata_result_id',cover.automatic_source_cover->>'metadata_result_id','candidate_set_sha256',ranking.digest
			)
		) END
	) END
) IS NOT TRUE
AND NOT EXISTS (
	-- A terminal River state alone proves no success: the worker can complete
	-- stale or superseded jobs without producing any durable cover evidence.
	SELECT 1 FROM publication_automatic_album album
	JOIN publication_namespace_state namespace ON namespace.singleton AND namespace.output_epoch=album.output_epoch
	JOIN app_setting setting ON setting.setting_name='publication_auto_complete_albums' AND setting.setting_value='true'
	JOIN publication_automatic_album_cover_demand demand ON demand.apply_operation_id=album.apply_operation_id
		AND demand.album_delivery=album.album_delivery
	JOIN river_job job ON job.id=demand.job_id
	WHERE album.release_id=issue.release_id
		AND demand.edition_id::text=issue.edition_id
		AND NOT demand.exhausted
		AND job.kind='automatic_album_first_cover_v1' AND job.queue IN ` + automaticFirstCoverQueuesSQL + `
		AND job.state IN ('available','pending','retryable','running','scheduled')
		AND GREATEST(job.created_at,job.attempted_at)>issue.failed_at
		AND job.args->>'apply_operation_id'=album.apply_operation_id::text
		AND job.args->>'delivery'=album.album_delivery::text
		AND job.args->>'release_id'=album.release_id::text
		AND job.args->>'edition_id'=demand.edition_id::text
		AND job.args->>'position_id'=demand.position_id::text
		AND COALESCE(job.args->'fallback','false'::jsonb)=to_jsonb(demand.fallback)
		AND (
			(album.local_layout IS NULL AND EXISTS (
				SELECT 1 FROM matching_apply_receipt receipt
				JOIN matching_apply_request request USING(apply_operation_id,group_id)
				JOIN matching_run_target target ON target.run_id=request.parent_run_id AND target.group_id=request.group_id
				JOIN incoming_group current_group ON current_group.id=target.group_id
				JOIN incoming_matching_generation generation ON generation.group_id=current_group.id
				JOIN incoming_match_evaluation evaluation ON evaluation.group_id=current_group.id
					AND evaluation.target_run_id=request.parent_run_id AND evaluation.evaluation_revision=request.evaluation_revision
					AND evaluation.calc_order=generation.committed_current_artist_order
				LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=current_group.id
				WHERE receipt.apply_operation_id=album.apply_operation_id AND receipt.outcome='applied'
					AND COALESCE(authority.mode,'automatic')='automatic'
					AND evaluation.result_kind IN ('` + MatchingArtistCurrentResultKind + `','` + MatchingFallbackCurrentResultKind + `')
			))
			OR (album.local_layout IS NOT NULL AND EXISTS (
				SELECT 1 FROM operation op
				JOIN incoming_group current_group ON current_group.id=CASE
					WHEN pg_input_is_valid(album.local_layout->>'group_id','uuid') THEN (album.local_layout->>'group_id')::uuid END
				JOIN incoming_matching_generation generation ON generation.group_id=current_group.id
				LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=current_group.id
				WHERE op.id=album.apply_operation_id AND op.kind='matching_evaluation_v1'
					AND op.state='succeeded' AND op.stage='local_fallback_applied'
					AND current_group.revision=album.local_layout->>'group_revision'
					AND CASE WHEN album.local_layout->>'outage_run_id'='00000000-0000-0000-0000-000000000000' THEN
						(NOT current_group.manual OR authority.revision>0)
						AND jsonb_typeof(album.local_layout->'observed_request_generation')='number'
						AND album.local_layout->'observed_request_generation'>'0'::jsonb
						AND ` + publicationLocalReceiptSQL + `
					ELSE
						NOT current_group.manual AND generation.current_run_id::text=album.local_layout->>'outage_run_id'
						AND to_jsonb(generation.high_water)=album.local_layout->'high_water'
					END
					AND generation.requested_generation>=CASE
						WHEN pg_input_is_valid(album.local_layout->>'observed_request_generation','bigint')
						THEN (album.local_layout->>'observed_request_generation')::bigint END
					AND COALESCE(authority.mode,'automatic')='automatic'
					AND to_jsonb(COALESCE(authority.revision,0))=album.local_layout->'authority_revision'
					AND NOT EXISTS (SELECT 1 FROM matching_local_recheck
						WHERE local_apply_operation_id=op.id AND state='publishing')
			))
		)
		AND EXISTS (
			SELECT 1 FROM release_track position
			CROSS JOIN LATERAL jsonb_array_elements(album.scope) slot
			WHERE position.release_id=album.release_id AND position.id=demand.position_id
				AND slot->>'position_id'=position.id::text
				AND jsonb_path_exists(slot,'$.work_ids[0]')
				AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
					WHERE p.apply_operation_id=album.apply_operation_id AND p.position_id=position.id AND p.done)
		)
)`
