package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func readScanPipelinePublicationWorkload(ctx context.Context, db bun.IDB, scanID uuid.UUID, attempt int, asOf time.Time) (ScanPipelineWorkload, bool, error) {
	var row struct {
		ScanPipelineWorkload `bun:",extend"`
		UnknownScope         bool
	}
	const query = `WITH RECURSIVE scan AS (
		SELECT * FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?
	),` + scanPipelineSuccessorLineageSQL + `,` + scanPipelinePublicationWorkloadCTEs + `
	SELECT active,ready,waiting_dependency,delayed,blocked,failed,unknown_scope FROM publication_workload`
	if err := db.NewRaw(query, scanID, attempt, asOf).Scan(ctx, &row); err != nil {
		return ScanPipelineWorkload{}, false, fmt.Errorf("read scan pipeline publication workload: %w", err)
	}
	return row.ScanPipelineWorkload, row.UnknownScope, nil
}

func readScanPipelinePublicationRetries(ctx context.Context, db bun.IDB, scanID uuid.UUID, attempt int, asOf time.Time) ([]scanPipelineRetryFact, error) {
	const query = `WITH RECURSIVE scan AS (
		SELECT * FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?
	),` + scanPipelineSuccessorLineageSQL + `,` + scanPipelinePublicationWorkloadCTEs + `,
	confirmed AS (
		SELECT candidate.output_epoch,candidate.position_id,candidate.operation_id,
			job.id AS job_id,job.kind,job.scheduled_at
		FROM pub_retry_candidates candidate JOIN river_job job ON job.id=candidate.job_id
		CROSS JOIN pub_clock clock
		WHERE ` + scanPipelineFutureRetrySQL + `
	), nearest AS (
		SELECT operation_id,job_id,kind,scheduled_at FROM confirmed
		ORDER BY scheduled_at,job_id LIMIT 1
	)
	SELECT 'publication' AS stage,
		(SELECT count(DISTINCT (output_epoch,position_id)) FROM confirmed) AS positions,
		EXISTS (SELECT 1 FROM pub_unknown_scope) AS partial,
		nearest.scheduled_at,nearest.job_id,nearest.kind,nearest.operation_id
	FROM nearest`
	var rows []scanPipelineRetryFact
	if err := db.NewRaw(query, scanID, attempt, asOf).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read scan pipeline publication retries: %w", err)
	}
	return rows, nil
}

// Its input is the scan-attempt keyed `work` from scanPipelineSuccessorLineageSQL.
// Deliveries are evidence about an obligation, not the unit of measurement.
// Several independently owned obligations for a position can be in different
// buckets. Repeated evidence in a bucket never inflates its count.
const scanPipelinePublicationWorkloadCTEs = `
	pub_clock AS (SELECT ?::timestamptz AS as_of),
	pub_tracks AS (
		SELECT work.scan_operation_id,work.scan_attempt,op.id,op.kind,op.attempt,op.river_job_id,op.finished_at,
			a.operation_id AS attempt_id,a.phase,a.prepared_lyrics,
			COALESCE(a.intent_kind,op.input_snapshot->>'intent_kind') AS intent_kind,
			COALESCE(a.frozen_inputs->'initial_lyrics'<>'null'::jsonb,false)
				OR COALESCE(a.frozen_inputs->'automatic_lyrics_retry'<>'null'::jsonb,false) AS needs_lyrics,
			COALESCE(a.epoch,CASE WHEN pg_input_is_valid(op.input_snapshot->>'output_epoch','uuid')
				THEN (op.input_snapshot->>'output_epoch')::uuid END) AS output_epoch,
			COALESCE(a.position_id,CASE WHEN pg_input_is_valid(op.input_snapshot->>'position_id','uuid')
				THEN (op.input_snapshot->>'position_id')::uuid END) AS position_id,
			` + publicationRefreshObservedGeneration + ` AS observed_generation,
			op.state,op.stage
		FROM work JOIN operation op USING (id)
		LEFT JOIN track_publication_attempt a ON a.operation_id=op.id
		LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=op.id
		WHERE op.kind='publish_track_v1' AND op.state IN ('queued','running','failed')
			-- A preserved end keeps explicit retries outside automatic lineage.
			AND (ending.operation_id IS NULL OR op.finished_at=ending.settled_at)
	),
	pub_current_tracks AS (
		SELECT op.*,delivery.id AS delivery_id,
			CASE
				WHEN op.state='failed' THEN 'failed'
				WHEN delivery.state IN ('discarded','cancelled') THEN 'failed'
				WHEN delivery.state='running' AND delivery.attempt>0
					AND ((op.state='running' AND claim.operation_id IS NOT NULL) OR delivery.kind='prepare_publication_assets_v1')
					THEN 'active'
				WHEN delivery.state IN ('available','scheduled','retryable') THEN
					CASE WHEN delivery.scheduled_at>(SELECT as_of FROM pub_clock) THEN 'delayed' ELSE 'ready' END
				ELSE 'blocked'
			END AS bucket
		FROM pub_tracks op
		JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=op.output_epoch
		JOIN release_track position ON position.id=op.position_id
		LEFT JOIN river_job delivery ON ` + currentOperationDeliveryMatch + `
			AND op.attempt_id IS NOT NULL
			AND CASE WHEN delivery.kind='publish_track_v1' THEN NOT op.needs_lyrics OR op.prepared_lyrics IS NOT NULL
				ELSE op.state='queued' AND op.phase='queued' AND op.needs_lyrics AND op.prepared_lyrics IS NULL END
		LEFT JOIN publication_execution_claim claim ON claim.operation_id=op.attempt_id
			AND delivery.kind='publish_track_v1' AND claim.epoch=op.output_epoch
			AND claim.application_attempt=op.attempt AND claim.river_job_id=delivery.id
			AND claim.river_attempt=delivery.attempt AND claim.state='executing'
		WHERE op.state<>'failed' OR (op.stage NOT IN ('waiting','retired') AND NOT EXISTS (
			SELECT 1 FROM track_publication_attempt successor JOIN operation newer ON newer.id=successor.operation_id
			WHERE successor.position_id=op.position_id AND successor.epoch=op.output_epoch
				AND successor.intent_kind=op.intent_kind AND newer.id<>op.id AND newer.created_at>op.finished_at
		))
	),
	pub_reconciliation AS (
		SELECT work.scan_operation_id,work.scan_attempt,request.output_epoch,request.position_id,
			CASE
				WHEN r.requested_generation IS NULL OR r.requested_generation<request.generation
					OR NOT EXISTS (SELECT 1 FROM publication_reconciliation_dirty_scope dirty
						WHERE dirty.output_epoch=request.output_epoch AND dirty.position_id=request.position_id
						  AND dirty.generation>r.reconciled_generation
						  AND dirty.generation<=r.requested_generation)
					THEN 'blocked'
				WHEN actionable.position_id IS NOT NULL THEN 'ready'
				WHEN owner.epoch=request.output_epoch AND owner_op.state IN ('queued','running') THEN 'waiting_dependency'
				ELSE 'blocked'
			END AS bucket
		FROM work JOIN scan_pipeline_publication_request request ON request.parent_operation_id=work.id
		JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=request.output_epoch
		JOIN release_track position ON position.id=request.position_id
		LEFT JOIN publication_reconciliation_request r ON r.output_epoch=request.output_epoch AND r.position_id=request.position_id
		LEFT JOIN track_publication_attempt owner ON owner.position_id=request.position_id
		LEFT JOIN operation owner_op ON owner_op.id=owner.operation_id AND owner_op.kind='publish_track_v1'
		LEFT JOIN (` + selectPendingPublicationUpdates + `) actionable
			ON actionable.output_epoch=request.output_epoch AND actionable.position_id=request.position_id
		WHERE request.settled_at IS NULL AND NOT request.manual
		  AND (r.reconciled_generation IS NULL OR r.reconciled_generation<request.generation)
		  AND NOT EXISTS (
			SELECT 1 FROM pub_current_tracks track
			JOIN scan_pipeline_publication link ON link.operation_id=track.id
			WHERE link.parent_operation_id=request.parent_operation_id
			  AND track.scan_operation_id=work.scan_operation_id AND track.scan_attempt=work.scan_attempt
			  AND track.output_epoch=request.output_epoch AND track.position_id=request.position_id
			  AND track.observed_generation>=to_jsonb(request.generation)
		  )
	),
	pub_album_grants AS (
		SELECT work.scan_operation_id,work.scan_attempt,ledger.apply_operation_id,ledger.completed_at,
			album.album_delivery,album.output_epoch,album.release_id,album.scope
		FROM work JOIN scan_pipeline_album ledger ON ledger.apply_operation_id=work.id
		LEFT JOIN publication_automatic_album album USING (apply_operation_id)
	),
	pub_album_planners AS MATERIALIZED (
		-- A restored planner or a committed lyrics wake may not replace the
		-- ledger's job pointer. The current grant, not the pointer, fences them.
		SELECT album.apply_operation_id,album.album_delivery,job.id,job.state,job.scheduled_at,
			job.args->>'first_lyrics_position' AS wake_position
		FROM (SELECT DISTINCT apply_operation_id,album_delivery FROM pub_album_grants WHERE completed_at IS NULL
			AND album_delivery IS NOT NULL) album
		JOIN river_job job ON job.kind='publication_auto_album_v1' AND job.queue='publication-auto-album'
			AND job.args->>'apply_operation_id'=album.apply_operation_id::text
			AND job.args->>'delivery'=album.album_delivery::text
		WHERE job.state IN ('available','scheduled','retryable') OR (job.state='running' AND job.attempt>0)
	),
	pub_album_scope AS (
		SELECT album.*,position.id AS position_id,
			child.position_job_id AS child_job_id,
			legacy.position_id IS NOT NULL AS legacy_position,
			COALESCE(child.done,legacy.done,false) AS done,
			COALESCE(child.failed,legacy.failed,false) AS failed
		FROM pub_album_grants album
		JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=album.output_epoch
		CROSS JOIN LATERAL jsonb_array_elements(album.scope) slot
		JOIN release_track position ON position.release_id=album.release_id AND position.id=CASE
			WHEN pg_input_is_valid(slot->>'position_id','uuid') THEN (slot->>'position_id')::uuid END
		LEFT JOIN publication_automatic_album_position child ON child.apply_operation_id=album.apply_operation_id
			AND child.position_id=position.id AND (child.done OR child.album_delivery=album.album_delivery)
		LEFT JOIN publication_automatic_album_legacy_position legacy ON legacy.apply_operation_id=album.apply_operation_id
			AND legacy.album_delivery=album.album_delivery AND legacy.position_id=position.id
		WHERE NOT EXISTS (SELECT 1 FROM track_publication current
				WHERE current.epoch=album.output_epoch AND current.position_id=position.id)
	),
	pub_album_live_scope AS (
		SELECT pos.* FROM pub_album_scope pos
		WHERE pos.completed_at IS NULL AND NOT pos.done
			AND (pos.child_job_id IS NOT NULL OR pos.legacy_position OR NOT EXISTS (
				SELECT 1 FROM publication_automatic_album_position sibling WHERE sibling.apply_operation_id=pos.apply_operation_id
					AND sibling.album_delivery=pos.album_delivery AND NOT sibling.done
				UNION ALL
				SELECT 1 FROM publication_automatic_album_legacy_position sibling WHERE sibling.apply_operation_id=pos.apply_operation_id
					AND sibling.album_delivery=pos.album_delivery))
	),
	pub_album_delivery_facts AS (
		SELECT pos.scan_operation_id,pos.scan_attempt,pos.output_epoch,pos.position_id,
			owner.role,owner.state,owner.scheduled_at,owner.job_id
		FROM pub_album_live_scope pos
		LEFT JOIN river_job child ON child.id=pos.child_job_id AND child.kind='automatic_album_position_v1'
			AND child.queue='publication-auto-album' AND child.args->>'apply_operation_id'=pos.apply_operation_id::text
			AND child.args->>'delivery'=pos.album_delivery::text AND child.args->>'position_id'=pos.position_id::text
			AND (child.state<>'running' OR child.attempt>0)
		LEFT JOIN publication_automatic_album_lyrics_demand lyrics USING (apply_operation_id,album_delivery,position_id)
		LEFT JOIN publication_first_lyrics_result result ON result.position_id=pos.position_id
		LEFT JOIN river_job lyrics_job ON lyrics_job.id=lyrics.job_id AND lyrics.demanded AND NOT lyrics.exhausted
			AND result.position_id IS NULL AND lyrics_job.kind='automatic_album_first_lyrics_v1' AND lyrics_job.queue='provider-lrclib'
			AND lyrics_job.args->>'apply_operation_id'=pos.apply_operation_id::text
			AND lyrics_job.args->>'delivery'=lyrics.job_delivery::text AND lyrics_job.args->>'position_id'=pos.position_id::text
			AND lyrics_job.args->>'lookup_key'=lyrics.lookup_key
			AND (lyrics_job.state<>'running' OR lyrics_job.attempt>0)
		LEFT JOIN publication_automatic_album_cover_demand cover USING (apply_operation_id,album_delivery)
		LEFT JOIN river_job cover_job ON cover_job.id=cover.job_id AND NOT cover.exhausted
			AND cover_job.kind='automatic_album_first_cover_v1' AND cover_job.queue IN ` + automaticFirstCoverQueuesSQL + `
			AND cover_job.args->>'apply_operation_id'=pos.apply_operation_id::text
			AND cover_job.args->>'delivery'=pos.album_delivery::text AND cover_job.args->>'release_id'=pos.release_id::text
			AND cover_job.args->>'edition_id'=cover.edition_id::text AND cover_job.args->>'position_id'=cover.position_id::text
			AND COALESCE(cover_job.args->'fallback','false'::jsonb)=to_jsonb(cover.fallback)
			AND pos.scope @> jsonb_build_array(jsonb_build_object('position_id',cover.position_id::text))
			AND (cover_job.state<>'running' OR cover_job.attempt>0)
		LEFT JOIN LATERAL (
			SELECT job.id,job.state,job.scheduled_at FROM pub_album_planners job
			WHERE job.apply_operation_id=pos.apply_operation_id AND job.album_delivery=pos.album_delivery
				AND (job.wake_position IS NULL OR job.wake_position=pos.position_id::text)
			ORDER BY (job.state='running') DESC,job.scheduled_at,job.id LIMIT 1
		) planner ON pos.child_job_id IS NULL AND NOT pos.legacy_position
		CROSS JOIN LATERAL (
			SELECT candidates.role,candidates.state,candidates.scheduled_at,candidates.job_id
			FROM (VALUES
				(1, pos.legacy_position, 'legacy', NULL, NULL, NULL),
				(2, pos.child_job_id IS NOT NULL, 'position', child.state, child.scheduled_at, child.id),
				(3, lyrics.job_id IS NOT NULL AND lyrics.demanded AND NOT lyrics.exhausted AND result.position_id IS NULL,
					'lyrics', lyrics_job.state, lyrics_job.scheduled_at, lyrics_job.id),
				(4, cover.job_id IS NOT NULL AND NOT cover.exhausted,
					CASE WHEN cover.position_id=pos.position_id THEN 'cover' ELSE 'cover_dependency' END,
					cover_job.state,cover_job.scheduled_at,cover_job.id),
				(5, true, 'planner', planner.state, planner.scheduled_at, planner.id)
			) AS candidates(priority,owned,role,state,scheduled_at,job_id)
			WHERE candidates.owned ORDER BY candidates.priority LIMIT 1
		) owner
	),
	pub_retry_candidates AS (
		-- Use only the selected owner. A retry in a lower-priority delivery
		-- cannot stand in for a ready, running, or missing primary owner.
		SELECT scan_operation_id,scan_attempt,output_epoch,position_id,
			delivery_id AS job_id,id AS operation_id
		FROM pub_current_tracks
		WHERE state IN ('queued','running') AND delivery_id IS NOT NULL
		UNION ALL
		SELECT scan_operation_id,scan_attempt,output_epoch,position_id,
			job_id,NULL::uuid AS operation_id
		FROM pub_album_delivery_facts
		-- A shared cover blocks its sibling positions but owns only its target.
		WHERE job_id IS NOT NULL AND role<>'cover_dependency'
	),
	pub_album_outcomes AS (
		SELECT album.scan_operation_id,album.scan_attempt,outcome.output_epoch,outcome.position_id,
			CASE WHEN outcome.reason IN ('automatic_publication_admission_failed',
				'automatic_publication_preparation_failed','automatic_publication_delivery_interrupted',
				'automatic_album_cover_unavailable','automatic_album_lyrics_unavailable') THEN 'failed' ELSE 'blocked' END AS bucket
		FROM pub_album_grants album JOIN automatic_publication_outcome outcome USING (apply_operation_id)
		JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=outcome.output_epoch
		JOIN release_track position ON position.id=outcome.position_id AND position.release_id=outcome.release_id
		WHERE outcome.state='blocked' AND outcome.reason NOT IN ('automatic_album_manual_source_required','automatic_album_manual_lyrics_required')
			AND NOT EXISTS (SELECT 1 FROM track_publication current
				WHERE current.epoch=outcome.output_epoch AND current.position_id=outcome.position_id)
	),
	pub_position_buckets AS (
		SELECT scan_operation_id,scan_attempt,output_epoch,position_id,bucket FROM pub_current_tracks
		UNION
		SELECT scan_operation_id,scan_attempt,output_epoch,position_id,bucket FROM pub_reconciliation
		UNION
		SELECT scan_operation_id,scan_attempt,output_epoch,position_id,bucket FROM pub_album_outcomes
		UNION
		SELECT scan_operation_id,scan_attempt,output_epoch,position_id,'failed' FROM pub_album_scope WHERE done AND failed
		UNION
		SELECT scan_operation_id,scan_attempt,output_epoch,position_id,
			CASE
				WHEN role='cover_dependency' AND state IN ('running','available','scheduled','retryable') THEN 'waiting_dependency'
				WHEN role='cover_dependency' THEN 'blocked'
				WHEN state='running' THEN 'active'
				WHEN state IN ('available','scheduled','retryable') THEN
					CASE WHEN scheduled_at>(SELECT as_of FROM pub_clock) THEN 'delayed' ELSE 'ready' END
				ELSE 'blocked'
			END FROM pub_album_delivery_facts
	),
	pub_unknown_scope AS (
		SELECT scan_operation_id,scan_attempt FROM pub_tracks
		WHERE state IN ('queued','running') AND (output_epoch IS NULL OR position_id IS NULL)
		UNION
		SELECT scan_operation_id,scan_attempt FROM pub_album_grants
		WHERE completed_at IS NULL AND scope IS NULL
		UNION
		SELECT work.scan_operation_id,work.scan_attempt
		FROM work JOIN scan_pipeline_publication link ON link.parent_operation_id=work.id
		LEFT JOIN operation downstream ON downstream.id=link.operation_id
		LEFT JOIN scan_pipeline_album album ON album.apply_operation_id=link.operation_id
		WHERE downstream.id IS NULL AND album.apply_operation_id IS NULL
	),
	publication_workload AS (
		SELECT scan.scan_operation_id,scan.scan_attempt,
			count(*) FILTER (WHERE bucket='active') AS active,
			count(*) FILTER (WHERE bucket='ready') AS ready,
			count(*) FILTER (WHERE bucket='waiting_dependency') AS waiting_dependency,
			count(*) FILTER (WHERE bucket='delayed') AS delayed,
			count(*) FILTER (WHERE bucket='blocked') AS blocked,
			count(*) FILTER (WHERE bucket='failed') AS failed,
			EXISTS (SELECT 1 FROM pub_unknown_scope unknown
				WHERE unknown.scan_operation_id=scan.scan_operation_id AND unknown.scan_attempt=scan.scan_attempt) AS unknown_scope
		FROM scan LEFT JOIN pub_position_buckets USING (scan_operation_id,scan_attempt)
		GROUP BY scan.scan_operation_id,scan.scan_attempt
	)`
