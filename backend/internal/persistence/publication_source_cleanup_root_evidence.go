package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Keep the receipt and final check on exactly the same publication projection.
// Both queries provide a scope row with position_id; source deletion must not
// change any of these namespace facts.
const sourceCleanupAbandonmentNamespace = `jsonb_build_object(
	'position', (SELECT to_jsonb(p) FROM release_track p WHERE p.id=scope.position_id),
	'current_publication', (SELECT to_jsonb(p) FROM track_publication p WHERE p.position_id=scope.position_id),
	'namespace_reservations', COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY r.namespace_claim_id,r.position_id,r.generation)
		FROM publication_namespace_reservation r WHERE r.position_id=scope.position_id OR r.namespace_claim_id IN
		(SELECT owned.namespace_claim_id FROM publication_namespace_reservation owned WHERE owned.position_id=scope.position_id
		 UNION SELECT c.id FROM publication_namespace_claim c WHERE c.owner_position_id=scope.position_id)),'[]'::jsonb),
	'namespace_claims', COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY c.id) FROM publication_namespace_claim c
		WHERE c.owner_position_id=scope.position_id OR EXISTS (SELECT 1 FROM publication_namespace_reservation r
			WHERE r.namespace_claim_id=c.id AND r.position_id=scope.position_id)),'[]'::jsonb))`

// The caller holds the root deletion's exclusive work-directory, output and
// source-mutation gates. River does not take those gates, so its live deliveries
// are additionally fenced by conditional writes against the captured tuples.
func captureSourceCleanupAbandonment(ctx context.Context, tx bun.Tx, rootID, originalID uuid.UUID, path string, locations int64) error {
	var evidence string
	err := tx.NewRaw(`WITH scope AS (
		SELECT root.id AS root_id, o.id AS original_id, p.id AS position_id, ns.output_epoch AS epoch,
			to_jsonb(root) AS root, to_jsonb(o) AS original, to_jsonb(c) AS original_claim,
			o.attempt AS original_attempt, o.river_job_id AS original_job_id, c.claim_uuid AS original_claim_id
		FROM source_root root
		CROSS JOIN publication_namespace_state ns
		JOIN operation o ON o.id=?
		JOIN release_track p ON p.id::text=o.input_snapshot->>'position_id'
		JOIN publication_execution_claim c ON c.operation_id=o.id
		WHERE root.id=? AND root.configured_path=? AND ns.singleton
		  AND (SELECT count(*) FROM source_location WHERE source_root_id=root.id)=?
		  AND NOT EXISTS (SELECT 1 FROM output_reset_journal WHERE state<>'finished')
		  AND o.kind='cleanup_publication_sources_v1' AND o.state='failed' AND o.stage='cleanup_recovery_required'
		  AND o.finished_at IS NOT NULL AND btrim(o.safe_error)<>'' AND o.attempt>0
		  AND o.input_snapshot->>'output_epoch'=ns.output_epoch::text
		  AND c.state='recovery_required' AND c.application_attempt=o.attempt AND c.river_job_id=o.river_job_id
		  AND c.epoch=ns.output_epoch AND c.river_attempt>0 AND c.claim_uuid<>? AND c.boot_uuid<>? AND c.delivery_token<>''
		  AND (SELECT count(*) FROM publication_execution_claim WHERE operation_id=o.id)=1
	), graph AS (
		SELECT scope.*, g.id AS grant_id, to_jsonb(g) AS grant, r.id AS retry_id, to_jsonb(r) AS retry,
			r.river_job_id AS retry_job_id, to_jsonb(rc) AS retry_claim,
			COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.item_id) FROM source_cleanup_recovery_item i
				WHERE i.original_operation_id=scope.original_id),'[]'::jsonb) AS frontier_items,
			to_jsonb(s) AS frontier_state
		FROM scope
		LEFT JOIN source_cleanup_explicit_retry g ON g.original_operation_id=scope.original_id
		LEFT JOIN operation r ON r.id=g.recovery_operation_id
		LEFT JOIN publication_execution_claim rc ON rc.operation_id=r.id
		LEFT JOIN source_cleanup_recovery_state s ON s.original_operation_id=scope.original_id
		WHERE EXISTS (SELECT 1 FROM source_cleanup_owner own WHERE own.operation_id=scope.original_id AND own.source_root_id=scope.root_id)
		  AND NOT EXISTS (
			SELECT 1 FROM source_cleanup_item item
			LEFT JOIN source_cleanup_owner own ON own.item_id=item.id
			WHERE item.operation_id=scope.original_id AND (
				ROW(own.operation_id,own.application_attempt,own.river_job_id,item.position_id,item.epoch)
				  IS DISTINCT FROM ROW(scope.original_id,scope.original_attempt,scope.original_job_id,scope.position_id,scope.epoch)
				OR item.source_snapshot->>'source_root_id' IS DISTINCT FROM own.source_root_id::text
				OR item.source_snapshot->>'source_location_id' IS DISTINCT FROM own.source_location_id::text
				OR item.source_snapshot->>'work_id' IS DISTINCT FROM own.work_id::text
				OR NOT EXISTS (SELECT 1 FROM source_location l WHERE l.id=own.source_location_id AND l.source_root_id=own.source_root_id)
				OR NOT EXISTS (SELECT 1 FROM source_analysis_work w WHERE w.id=own.work_id
					AND w.source_root_id=own.source_root_id AND w.location_id=own.source_location_id)))
		  AND (g.id IS NULL AND s.original_operation_id IS NULL OR (
			ROW(g.position_id,g.epoch,g.original_application_attempt,g.original_river_job_id,g.original_claim_uuid)
			  =ROW(scope.position_id,scope.epoch,scope.original_attempt,scope.original_job_id,scope.original_claim_id)
			AND r.kind='retry_publication_sources_v1' AND r.state='failed'
			AND r.input_snapshot->>'position_id'=scope.position_id::text AND r.input_snapshot->>'output_epoch'=scope.epoch::text
			AND r.input_snapshot->>'original_operation_id'=scope.original_id::text
			AND r.input_snapshot->>'original_claim_uuid'=scope.original_claim_id::text
			AND (SELECT count(*) FROM source_cleanup_explicit_retry_item WHERE retry_id=g.id)
				=(SELECT count(*) FROM source_cleanup_item WHERE operation_id=scope.original_id)
			AND NOT EXISTS (SELECT 1 FROM source_cleanup_owner own WHERE own.operation_id=scope.original_id AND NOT EXISTS (
				SELECT 1 FROM source_cleanup_explicit_retry_item ref WHERE ref.retry_id=g.id AND ref.original_operation_id=own.operation_id
					AND ref.item_id=own.item_id AND ref.owner_uuid=own.owner_uuid))
			AND (g.consumed_claim_uuid IS NULL AND rc.operation_id IS NULL AND NOT EXISTS (
				SELECT 1 FROM source_cleanup_explicit_retry_resolution WHERE retry_id=g.id)
			  OR g.consumed_claim_uuid IS NOT NULL AND rc.state='recovery_required' AND rc.river_attempt>0
				AND rc.claim_uuid<>? AND rc.boot_uuid<>? AND rc.delivery_token<>''
				AND rc.epoch=scope.epoch AND (SELECT count(*) FROM publication_execution_claim WHERE operation_id=r.id)=1
				AND ROW(rc.application_attempt,rc.river_job_id,rc.claim_uuid,r.attempt,r.river_job_id)
				  =ROW(g.consumed_application_attempt,g.consumed_river_job_id,g.consumed_claim_uuid,g.consumed_application_attempt,g.consumed_river_job_id)
				AND r.finished_at IS NOT NULL AND btrim(r.safe_error)<>'' AND r.stage='cleanup_retry_recovery_required'
				AND EXISTS (SELECT 1 FROM river_job j WHERE j.id=r.river_job_id AND j.kind=r.kind AND j.args->>'operation_id'=r.id::text)
				AND NOT EXISTS (SELECT 1 FROM source_cleanup_explicit_retry_resolution res WHERE res.retry_id=g.id AND
					ROW(res.recovery_operation_id,res.application_attempt,res.river_job_id,res.claim_uuid)
					  IS DISTINCT FROM ROW(r.id,rc.application_attempt,rc.river_job_id,rc.claim_uuid)))
			AND (g.frontier_revision IS NULL AND s.original_operation_id IS NULL
			  OR g.frontier_revision=s.revision AND s.proof->'folded_items'=(SELECT jsonb_agg(to_jsonb(i) ORDER BY i.item_id)
				FROM source_cleanup_recovery_item i WHERE i.original_operation_id=scope.original_id)
			  AND NOT EXISTS (SELECT 1 FROM source_cleanup_item item WHERE item.operation_id=scope.original_id AND NOT EXISTS (
				SELECT 1 FROM source_cleanup_recovery_item i WHERE i.original_operation_id=scope.original_id AND i.item_id=item.id)))))
	), jobs AS (
		SELECT j.id,j.kind,j.args,j.state FROM river_job j CROSS JOIN graph g
		WHERE j.id IN (g.original_job_id,g.retry_job_id)
		   OR j.kind='cleanup_publication_sources_v1' AND j.args->>'operation_id'=g.original_id::text
		   OR j.kind='retry_publication_sources_v1' AND j.args->>'operation_id'=g.retry_id::text
	)
	SELECT (jsonb_build_object('version',1,'root_id',scope.root_id,'root',scope.root,
		'original_operation_id',scope.original_id,'original_operation',scope.original,'original_claim',scope.original_claim,
		'items', COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.id) FROM source_cleanup_item i WHERE i.operation_id=scope.original_id),'[]'::jsonb),
		'owners', COALESCE((SELECT jsonb_agg(to_jsonb(o) ORDER BY o.item_id) FROM source_cleanup_owner o WHERE o.operation_id=scope.original_id),'[]'::jsonb),
		'retry_grant',scope.grant,'retry_operation',scope.retry,'retry_claim',scope.retry_claim,
		'retry_items',COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.item_id) FROM source_cleanup_explicit_retry_item i WHERE i.retry_id=scope.grant_id),'[]'::jsonb),
		'retry_resolutions',COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY r.item_id) FROM source_cleanup_explicit_retry_resolution r WHERE r.retry_id=scope.grant_id),'[]'::jsonb),
		'recovery_state',scope.frontier_state,'recovery_items',scope.frontier_items,
		'river_jobs',COALESCE((SELECT jsonb_agg(to_jsonb(j) ORDER BY j.id) FROM jobs j),'[]'::jsonb),
		'position_id',scope.position_id,'epoch',scope.epoch) || `+sourceCleanupAbandonmentNamespace+`)::text
	FROM graph scope WHERE NOT EXISTS (SELECT 1 FROM jobs j WHERE j.state='running'
		OR j.id=scope.original_job_id AND (j.kind<>'cleanup_publication_sources_v1' OR j.args->>'operation_id' IS DISTINCT FROM scope.original_id::text)
		OR j.id=scope.retry_job_id AND (j.kind<>'retry_publication_sources_v1' OR j.args->>'operation_id' IS DISTINCT FROM scope.retry_id::text))`,
		originalID, rootID, path, locations, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil).Scan(ctx, &evidence)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("source cleanup abandonment lacks an exact returned owner or still has a running delivery")
	}
	if err != nil {
		return fmt.Errorf("read source cleanup abandonment graph: %w", err)
	}
	_, err = tx.NewRaw(`INSERT INTO source_cleanup_root_abandonment
		(original_operation_id,root_id,confirmed_path,confirmed_location_count,evidence)
		VALUES (?,?,?,?,?::jsonb)`, originalID, rootID, path, locations, evidence).Exec(ctx)
	return err
}

func validateSourceCleanupAbandonmentRetired(ctx context.Context, tx bun.Tx, rootID uuid.UUID) error {
	var invalid bool
	if err := tx.NewRaw(`WITH scope AS (
		SELECT receipt.*, (receipt.evidence->>'position_id')::uuid AS position_id,
			(receipt.evidence#>>'{retry_operation,id}')::uuid AS retry_id
		FROM source_cleanup_root_abandonment receipt WHERE root_id=? AND transaction_id=pg_current_xact_id()
	)
	SELECT EXISTS (SELECT 1 FROM scope WHERE
		(EXISTS (SELECT 1 FROM source_root WHERE id=scope.root_id))
		OR EXISTS (SELECT 1 FROM publication_source_hold WHERE source_root_id=scope.root_id)
		OR EXISTS (SELECT 1 FROM source_cleanup_owner WHERE source_root_id=scope.root_id OR operation_id=scope.original_operation_id)
		OR EXISTS (SELECT 1 FROM operation WHERE id IN (scope.original_operation_id,scope.retry_id))
		OR EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id IN (scope.original_operation_id,scope.retry_id))
		OR EXISTS (SELECT 1 FROM source_cleanup_item WHERE operation_id=scope.original_operation_id)
		OR EXISTS (SELECT 1 FROM source_cleanup_explicit_retry WHERE original_operation_id=scope.original_operation_id)
		OR EXISTS (SELECT 1 FROM source_cleanup_recovery_state WHERE original_operation_id=scope.original_operation_id)
		OR EXISTS (SELECT 1 FROM source_cleanup_recovery_item WHERE original_operation_id=scope.original_operation_id)
		OR (SELECT output_epoch FROM publication_namespace_state WHERE singleton)::text IS DISTINCT FROM scope.evidence->>'epoch'
		OR `+sourceCleanupAbandonmentNamespace+` IS DISTINCT FROM jsonb_build_object(
			'position',scope.evidence->'position','current_publication',scope.evidence->'current_publication',
			'namespace_claims',scope.evidence->'namespace_claims','namespace_reservations',scope.evidence->'namespace_reservations')
		OR EXISTS (SELECT 1 FROM river_job j WHERE j.state IN ('running','available','pending','retryable','scheduled') AND (
			j.kind='cleanup_publication_sources_v1' AND j.args->>'operation_id'=scope.original_operation_id::text
			OR j.kind='retry_publication_sources_v1' AND j.args->>'operation_id'=scope.retry_id::text))
		OR EXISTS (SELECT 1 FROM jsonb_array_elements(scope.evidence->'river_jobs') captured(value)
			JOIN river_job j ON j.id=(value->>'id')::bigint WHERE
				j.kind IS DISTINCT FROM value->>'kind' OR j.args IS DISTINCT FROM value->'args'
				OR j.state IN ('running','available','pending','retryable','scheduled')))`, rootID).Scan(ctx, &invalid); err != nil {
		return err
	}
	if invalid {
		return fmt.Errorf("source cleanup abandonment retained authority or changed publication namespace evidence")
	}
	return nil
}
