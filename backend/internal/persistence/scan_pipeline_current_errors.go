package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ScanPipelineCurrentErrors overlays one scan attempt on the Operations
// dashboard. Nil counts mean that the stage cannot be measured exactly.
type ScanPipelineCurrentErrors struct {
	ScanID                   uuid.UUID `bun:"scan_operation_id"`
	Attempt                  int       `bun:"scan_attempt"`
	Scan                     *int
	Analysis                 *int
	Grouping                 *int
	Matching                 *int
	Publication              *int
	MatchingManual           *int                         // Incoming groups with an exact unresolved manual disposition.
	PublicationManual        *int                         // Output positions with an exact unresolved manual disposition.
	ArtworkFailures          []ScanPipelineArtworkFailure `bun:"artwork_failures,type:jsonb"`
	ArtworkFailuresTruncated bool                         `bun:"-"`
}

// ReadScanPipelineCurrentErrors derives a new, read-only view over the bounded
// dashboard run list. It never uses the terminal ledger as live state.
func (repository *SourceInventoryRepository) ReadScanPipelineCurrentErrors(
	ctx context.Context,
	refs []PipelineScanRunRef,
) ([]ScanPipelineCurrentErrors, error) {
	var rows []ScanPipelineCurrentErrors
	if len(refs) == 0 {
		return []ScanPipelineCurrentErrors{}, nil
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw("SET LOCAL jit = off").Exec(ctx); err != nil {
			return fmt.Errorf("disable jit for scan pipeline current errors: %w", err)
		}
		var err error
		rows, err = readScanPipelineCurrentErrorsTx(ctx, tx, refs)
		return err
	})
	return rows, err
}

func readScanPipelineCurrentErrorsTx(ctx context.Context, tx bun.Tx, refs []PipelineScanRunRef) ([]ScanPipelineCurrentErrors, error) {
	rows := make([]ScanPipelineCurrentErrors, 0, len(refs))
	type scanKey struct {
		ID      uuid.UUID `json:"scan_operation_id"`
		Attempt int       `json:"scan_attempt"`
	}
	keys := make([]scanKey, 0, len(refs))
	for _, ref := range refs {
		keys = append(keys, scanKey{ID: ref.ScanID, Attempt: ref.Attempt})
	}
	input, err := json.Marshal(keys)
	if err != nil {
		return nil, fmt.Errorf("encode scan pipeline references: %w", err)
	}
	err = tx.NewRaw(scanPipelineCurrentErrorsSQL, string(input), bun.Ident("parent.id"),
		maxScanPipelineArtworkFailures+1).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("read scan pipeline current errors: %w", err)
	}
	for i := range rows {
		row := &rows[i]
		if len(row.ArtworkFailures) > maxScanPipelineArtworkFailures {
			row.ArtworkFailures = row.ArtworkFailures[:maxScanPipelineArtworkFailures]
			row.ArtworkFailuresTruncated = true
		}
	}
	return rows, nil
}

const scanPipelineCurrentErrorsSQL = `WITH RECURSIVE
	scan AS (
		SELECT run.*
		FROM scan_pipeline_run run
		JOIN (SELECT DISTINCT * FROM jsonb_to_recordset(?::jsonb) AS ref(scan_operation_id uuid,scan_attempt int)) refs
		USING(scan_operation_id,scan_attempt)
	),` + scanPipelineSuccessorLineageSQL + `,
	ops AS (
		SELECT work.scan_operation_id,work.scan_attempt,op.id,op.kind,op.state,op.stage,op.finished_at,
			op.safe_error,op.input_snapshot,
			op.kind = 'publish_track_v1' AS publication,
			run.quiesced_at IS NOT NULL OR EXISTS (
				SELECT 1 FROM matching_run_target old_target
				JOIN incoming_matching_generation generation ON generation.group_id=old_target.group_id
				JOIN matching_run_target new_target ON new_target.run_id=generation.current_run_id
					AND new_target.group_id=old_target.group_id
				JOIN matching_run replacement ON replacement.id=new_target.run_id
				JOIN operation newer ON newer.id=replacement.operation_id
				WHERE old_target.run_id=run.id AND run.fence_version=2
					AND new_target.target_generation>old_target.target_generation
					AND replacement.quiesced_at IS NULL AND newer.stage<>'stale'
			) AS superseded
		FROM work JOIN operation op USING(id)
		LEFT JOIN matching_run run ON run.operation_id=op.id
	),
	matching_errors AS (
		SELECT child.scan_operation_id,child.scan_attempt,child.id
		FROM ops child JOIN operation op ON op.id=child.id
		WHERE NOT child.publication AND child.state='failed' AND NOT child.superseded
			AND ` + currentMusicBrainzFailureVisible + `
			AND NOT EXISTS (
				SELECT 1 FROM matching_provider_dependency dependency
				JOIN ops parent ON parent.id=dependency.parent_run_id
					AND parent.scan_operation_id=child.scan_operation_id AND parent.scan_attempt=child.scan_attempt
				WHERE dependency.request_id=child.id AND dependency.terminal_outcome='failed'
					AND parent.kind='matching_evaluation_v1'
					AND (
						(dependency.parent_failure_at=parent.finished_at AND parent.state='failed'
						 AND child.finished_at<=dependency.settled_at AND dependency.settled_at<=parent.finished_at)
						OR (child.kind='provider_recording_lookup' AND dependency.current_calculation_recording_used
							AND child.finished_at<=dependency.settled_at)
					)
			)
	),
	publication_errors AS (
		SELECT op.scan_operation_id,op.scan_attempt,op.id FROM ops op
		WHERE op.kind='publish_track_v1' AND op.state='failed'
			-- A newer attempt must own the same position, epoch and intent.
			AND NOT EXISTS (
				SELECT 1 FROM track_publication_attempt attempt JOIN operation newer ON newer.id=attempt.operation_id
				WHERE attempt.position_id=(op.input_snapshot->>'position_id')::uuid
					AND attempt.epoch=(op.input_snapshot->>'output_epoch')::uuid
					AND attempt.intent_kind=op.input_snapshot->>'intent_kind'
					AND newer.id<>op.id AND newer.created_at>op.finished_at
			)
	),
	albums AS (
		SELECT work.scan_operation_id,work.scan_attempt,album.apply_operation_id,album.artwork_failure_release_id,
			album.artwork_failure_release_id IS NULL AND (
				album.failed OR (album.completed_at IS NULL AND NOT dependency.owned
					AND COALESCE(job.state IN ('discarded','cancelled'),false))
			) AS historical_failure,
			album.completed_at IS NULL AND album.artwork_failure_release_id IS NULL AND namespace.singleton IS TRUE AND NOT dependency.owned
				AND COALESCE(job.state IN ('discarded','cancelled')
					AND job.kind='publication_auto_album_v1' AND job.queue='` + PublicationAutoAlbumQueue + `'
					AND job.args->>'apply_operation_id'=album.apply_operation_id::text
					AND job.args->>'delivery'=request.album_delivery::text,false) AS current_failure
		FROM work JOIN scan_pipeline_album album ON album.apply_operation_id=work.id
		LEFT JOIN river_job job ON job.id=album.job_id
		LEFT JOIN publication_automatic_album request USING(apply_operation_id)
		LEFT JOIN publication_namespace_state namespace ON namespace.singleton AND namespace.output_epoch=request.output_epoch
		CROSS JOIN LATERAL (
			SELECT EXISTS (SELECT 1 FROM publication_automatic_album_position p
					WHERE p.apply_operation_id=request.apply_operation_id AND (p.done OR p.album_delivery=request.album_delivery))
				OR EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position p
					WHERE p.apply_operation_id=request.apply_operation_id AND p.album_delivery=request.album_delivery)
				OR EXISTS (SELECT 1 FROM publication_automatic_album_lyrics_demand d
					WHERE d.apply_operation_id=request.apply_operation_id AND d.album_delivery=request.album_delivery AND d.demanded)
				OR EXISTS (SELECT 1 FROM publication_automatic_album_cover_demand d
					WHERE d.apply_operation_id=request.apply_operation_id AND d.album_delivery=request.album_delivery) AS owned
		) dependency
	),
	current_artwork AS (
		` + currentArtworkIssuesSQL + `
	),
	artwork_errors AS (
		SELECT DISTINCT album.scan_operation_id,album.scan_attempt,issue.release_id,issue.reason
		FROM albums album JOIN current_artwork issue
			ON issue.apply_operation_id=album.apply_operation_id AND issue.release_id=album.artwork_failure_release_id
	),` + scanPipelineCurrentManualSQL + `
	SELECT scan.scan_operation_id,scan.scan_attempt,
		(CASE WHEN source.attempt=scan.scan_attempt AND source.state='failed' THEN 1 ELSE 0 END) AS scan,
		CASE WHEN (COALESCE((scan.result->>'Failed')::int,0)>0 AND analysis.recorded=0) OR analysis.missing
			THEN NULL ELSE analysis.failed END AS analysis,
		0 AS grouping,
		CASE WHEN COALESCE((scan.result->'Matching'->>'TerminalErrors')::int,0)>0 AND
			(lineage.missing OR NOT EXISTS (SELECT 1 FROM ops op WHERE op.scan_operation_id=scan.scan_operation_id
				AND op.scan_attempt=scan.scan_attempt AND NOT op.publication))
			THEN NULL ELSE (SELECT count(*) FROM matching_errors error
				WHERE error.scan_operation_id=scan.scan_operation_id AND error.scan_attempt=scan.scan_attempt)
		END AS matching,
		CASE WHEN publication.failed=0 AND publication.history_only THEN NULL ELSE publication.failed
		END AS publication,
		CASE WHEN matching_manual.unmeasured THEN NULL ELSE matching_manual.total END AS matching_manual,
		CASE WHEN lineage.missing OR publication_manual.unmeasured THEN NULL ELSE publication_manual.total END AS publication_manual,
		(
			SELECT jsonb_agg(jsonb_build_object('release_id',details.release_id,'reason',details.reason)
				ORDER BY details.release_id,details.reason)
			FROM (SELECT release_id,reason FROM artwork_errors error WHERE error.scan_operation_id=scan.scan_operation_id
				AND error.scan_attempt=scan.scan_attempt ORDER BY release_id,reason LIMIT ?) details
		) AS artwork_failures
	FROM scan JOIN operation source ON source.id=scan.scan_operation_id
	CROSS JOIN LATERAL (
		SELECT count(*) FILTER (WHERE link.outcome='failed') AS recorded,
			COALESCE(bool_or(step.work_id IS NULL AND link.outcome='failed'),false) AS missing,
			count(*) FILTER (WHERE step.state='failed' AND link.outcome IS DISTINCT FROM 'superseded') AS failed
		FROM scan_pipeline_analysis link
		LEFT JOIN source_analysis_step step ON step.work_id=link.work_id AND step.step=link.step
		WHERE link.scan_operation_id=scan.scan_operation_id AND link.scan_attempt=scan.scan_attempt
	) analysis
	CROSS JOIN LATERAL (
		SELECT EXISTS (
			SELECT 1 FROM work LEFT JOIN operation op USING(id)
			WHERE work.scan_operation_id=scan.scan_operation_id AND work.scan_attempt=scan.scan_attempt AND op.id IS NULL
				AND NOT EXISTS (SELECT 1 FROM albums album WHERE album.scan_operation_id=work.scan_operation_id
					AND album.scan_attempt=work.scan_attempt AND album.apply_operation_id=work.id)
		) AS missing
	) lineage
	CROSS JOIN LATERAL (
		-- The settled album receipt is historical only. An unresolved
		-- non-cover album error needs an exact current delivery.
		SELECT
			(SELECT count(*) FROM publication_errors error WHERE error.scan_operation_id=scan.scan_operation_id
				AND error.scan_attempt=scan.scan_attempt)
			+ (SELECT count(*) FROM albums album WHERE album.scan_operation_id=scan.scan_operation_id
				AND album.scan_attempt=scan.scan_attempt AND album.current_failure)
			+ (SELECT count(*) FROM artwork_errors error WHERE error.scan_operation_id=scan.scan_operation_id
				AND error.scan_attempt=scan.scan_attempt) AS failed,
			EXISTS (SELECT 1 FROM albums album WHERE album.scan_operation_id=scan.scan_operation_id
				AND album.scan_attempt=scan.scan_attempt AND album.historical_failure AND NOT album.current_failure)
			OR (COALESCE((scan.result->'Publication'->>'TerminalErrors')::int,0)>0
				AND NOT EXISTS (SELECT 1 FROM ops op WHERE op.scan_operation_id=scan.scan_operation_id
					AND op.scan_attempt=scan.scan_attempt AND op.publication)
				AND NOT EXISTS (SELECT 1 FROM albums album WHERE album.scan_operation_id=scan.scan_operation_id
					AND album.scan_attempt=scan.scan_attempt)) AS history_only
	) publication
	CROSS JOIN LATERAL (
		SELECT count(*) AS total,
			EXISTS (SELECT 1 FROM matching_runs run WHERE run.scan_operation_id=scan.scan_operation_id AND run.scan_attempt=scan.scan_attempt
				AND NOT EXISTS (SELECT 1 FROM operation op WHERE op.id=run.run_id))
			OR (COALESCE((scan.result->'Matching'->>'ManualRequired')::int,0)>0 AND NOT EXISTS (
				SELECT 1 FROM matching_manual_origins origin
				WHERE origin.scan_operation_id=scan.scan_operation_id AND origin.scan_attempt=scan.scan_attempt)) AS unmeasured
		FROM matching_manual_groups manual
		WHERE manual.scan_operation_id=scan.scan_operation_id AND manual.scan_attempt=scan.scan_attempt
	) matching_manual
	CROSS JOIN LATERAL (
		SELECT count(*) AS total,
			(COALESCE((scan.result->'Publication'->>'ManualRequired')::int,0)>0
				AND NOT EXISTS (SELECT 1 FROM publication_manual_origins origin
					WHERE origin.scan_operation_id=scan.scan_operation_id AND origin.scan_attempt=scan.scan_attempt
						AND origin.position_id IS NOT NULL))
			OR EXISTS (
				SELECT 1 FROM work JOIN scan_pipeline_album album ON album.apply_operation_id=work.id
				WHERE work.scan_operation_id=scan.scan_operation_id AND work.scan_attempt=scan.scan_attempt
					AND album.manual_failure_reason IS NOT NULL AND NOT EXISTS (
						SELECT 1 FROM automatic_publication_outcome outcome WHERE outcome.apply_operation_id=album.apply_operation_id
							AND outcome.position_id=album.manual_failure_position_id)) AS unmeasured
		FROM publication_manual_positions manual
		WHERE manual.scan_operation_id=scan.scan_operation_id AND manual.scan_attempt=scan.scan_attempt
	) publication_manual`

// These Inbox facts carry the scan lineage keys before joining current
// authorities. Neither a newer evaluation on the same group nor an unrelated
// publication at the same position can contribute manual work to this attempt.
const scanPipelineCurrentManualSQL = `
	matching_manual_origins(scan_operation_id,scan_attempt,group_id,generation,run_id,manual_authority) AS (
		SELECT link.scan_operation_id,link.scan_attempt,link.group_id,link.generation,NULL::uuid,true
		FROM scan JOIN scan_pipeline_match_request link USING(scan_operation_id,scan_attempt) WHERE link.manual
		UNION ALL SELECT scan_operation_id,scan_attempt,group_id,acknowledged_generation,NULL::uuid,false FROM dispositions WHERE manual
		UNION ALL SELECT run.scan_operation_id,run.scan_attempt,review.group_id,NULL::bigint,run.run_id,false
			FROM matching_runs run JOIN scan_pipeline_match_review review USING(run_id)
		UNION ALL SELECT op.scan_operation_id,op.scan_attempt,target.group_id,NULL::bigint,op.id,false
			FROM ops op JOIN matching_run_target target ON target.run_id=op.id WHERE op.stage='manual_review' AND NOT op.superseded
		UNION ALL SELECT op.scan_operation_id,op.scan_attempt,request.group_id,NULL::bigint,request.parent_run_id,false
			FROM ops op JOIN matching_apply_request request ON request.apply_operation_id=op.id
			WHERE op.stage='review_required' AND NOT op.superseded
	),
	matching_manual_groups AS (
		SELECT DISTINCT origin.scan_operation_id,origin.scan_attempt,origin.group_id
		FROM matching_manual_origins origin
		JOIN incoming_group groups ON groups.id=origin.group_id
		LEFT JOIN incoming_matching_generation generation ON generation.group_id=groups.id
		LEFT JOIN incoming_match_evaluation review ON review.group_id=groups.id AND review.target_run_id=origin.run_id
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=groups.id
		WHERE (
			(origin.run_id IS NULL AND origin.generation=COALESCE(generation.requested_generation,0)
				AND (NOT origin.manual_authority OR groups.manual OR authority.mode='manual')) OR
			(review.target_run_id IS NOT NULL AND review.group_revision=groups.revision AND NOT review.canonical_review_stale
				AND review.matching_authority_revision=COALESCE(authority.revision,0))
		) AND EXISTS (
			SELECT 1 FROM incoming_group_member member WHERE member.group_id=groups.id AND NOT EXISTS (
				SELECT 1 FROM incoming_group_member_location witness
				JOIN source_work_variant_identity identity ON identity.work_id=witness.work_id
				JOIN track_source link ON link.media_variant_id=identity.media_variant_id
				WHERE witness.group_id=member.group_id AND witness.variant_id=member.variant_id))
	),
	publication_manual_origins(scan_operation_id,scan_attempt,output_epoch,position_id,unresolved) AS (
		SELECT work.scan_operation_id,work.scan_attempt,outcome.output_epoch,outcome.position_id,
			outcome.state='blocked' AND outcome.reason IN ('automatic_album_manual_source_required','automatic_album_manual_lyrics_required')
				AND EXISTS (SELECT 1 FROM release_track position WHERE position.id=outcome.position_id AND position.release_id=outcome.release_id)
				AND NOT EXISTS (SELECT 1 FROM track_publication current
				WHERE current.epoch=outcome.output_epoch AND current.position_id=outcome.position_id)
				AND NOT EXISTS (SELECT 1 FROM track_publication_attempt successor JOIN operation op ON op.id=successor.operation_id
					WHERE successor.epoch=outcome.output_epoch AND successor.position_id=outcome.position_id
						AND op.state IN ('queued','running'))
		FROM work JOIN automatic_publication_outcome outcome ON outcome.apply_operation_id=work.id
		WHERE outcome.reason IN ('automatic_album_manual_source_required','automatic_album_manual_lyrics_required')
			OR EXISTS (SELECT 1 FROM scan_pipeline_album album WHERE album.apply_operation_id=outcome.apply_operation_id
				AND album.manual_failure_position_id=outcome.position_id)
		UNION ALL
		SELECT work.scan_operation_id,work.scan_attempt,request.output_epoch,request.position_id,
			current.requested_generation=request.generation AND current.reconciled_generation<request.generation
				AND op.state='failed' AND op.finished_at<=request.settled_at
		FROM work JOIN scan_pipeline_publication_request request ON request.parent_operation_id=work.id
		LEFT JOIN publication_reconciliation_request current USING(output_epoch,position_id)
		LEFT JOIN track_publication_attempt owner ON owner.epoch=request.output_epoch AND owner.position_id=request.position_id
		LEFT JOIN operation op ON op.id=owner.operation_id
		WHERE request.manual AND request.settled_at IS NOT NULL
		UNION ALL
		SELECT op.scan_operation_id,op.scan_attempt,member.output_epoch,member.position_id,
			op.state='failed' AND member.committed_at IS NULL
		FROM ops op JOIN matching_local_recheck_publication member ON member.operation_id=op.id
		UNION ALL
		SELECT op.scan_operation_id,op.scan_attempt,owner.epoch,owner.position_id,
			op.state='failed' AND ending.settled_at=op.finished_at
		FROM ops op JOIN scan_pipeline_operation_end ending ON ending.operation_id=op.id AND ending.manual
		LEFT JOIN track_publication_attempt owner ON owner.operation_id=op.id
		WHERE op.publication
	),
	publication_manual_positions AS (
		SELECT DISTINCT origin.scan_operation_id,origin.scan_attempt,origin.position_id
		FROM publication_manual_origins origin
		JOIN publication_namespace_state namespace ON namespace.singleton AND namespace.output_epoch=origin.output_epoch
		JOIN release_track position ON position.id=origin.position_id
		WHERE origin.unresolved
	)`
