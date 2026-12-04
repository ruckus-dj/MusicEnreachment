package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type ScanPipelineStageStatus struct {
	Pending        int
	TerminalErrors int
	ManualRequired int
}

// ScanPipelineStatus reports automatic work for one scan attempt, rather than
// everything currently queued on its source root. FinishedAt is immutable once
// observed and excludes waits for manual review.
type ScanPipelineStatus struct {
	ScanPipelineAnalysisStatus
	Matching    ScanPipelineStageStatus
	Publication ScanPipelineStageStatus
	FinishedAt  *time.Time
}

// ReadScanPipelineStatus reads a consistent snapshot and freezes the first
// terminal snapshot. No dispatcher or retry behavior depends on this ledger.
func (repository *SourceInventoryRepository) ReadScanPipelineStatus(ctx context.Context, scanID uuid.UUID, attempt int) (ScanPipelineStatus, error) {
	return repository.readScanPipelineStatus(ctx, scanID, attempt, true)
}

// ReadScanPipelineStatusReadOnly derives the same status without freezing it.
// Read-only callers such as the Operations snapshot must not compete for the
// single terminal ledger write.
func (repository *SourceInventoryRepository) ReadScanPipelineStatusReadOnly(ctx context.Context, scanID uuid.UUID, attempt int) (ScanPipelineStatus, error) {
	return repository.readScanPipelineStatus(ctx, scanID, attempt, false)
}

func (repository *SourceInventoryRepository) readScanPipelineStatus(ctx context.Context, scanID uuid.UUID, attempt int, freeze bool) (ScanPipelineStatus, error) {
	var status ScanPipelineStatus
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: !freeze}, func(ctx context.Context, tx bun.Tx) error {
		var stored sql.NullString
		if err := tx.NewRaw(`SELECT result::text FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?`,
			scanID, attempt).Scan(ctx, &stored); err != nil {
			return err
		}
		if stored.Valid {
			return json.Unmarshal([]byte(stored.String), &status)
		}
		var err error
		status.ScanPipelineAnalysisStatus, err = readScanPipelineAnalysisStatus(ctx, tx, scanID, attempt)
		if err != nil {
			return err
		}
		next, err := readScanPipelineSuccessors(ctx, tx, scanID, attempt)
		if err != nil {
			return err
		}
		status.Matching = ScanPipelineStageStatus{Pending: next.MatchingPending, TerminalErrors: next.MatchingFailed, ManualRequired: next.MatchingManual}
		status.Publication = ScanPipelineStageStatus{Pending: next.PublicationPending, TerminalErrors: next.PublicationFailed, ManualRequired: next.PublicationManual}
		if status.ScanFinishedAt == nil || status.GroupingPending || status.Pending != 0 ||
			status.ActiveAnalysisOperations != 0 || status.Matching.Pending != 0 || status.Publication.Pending != 0 {
			return nil
		}
		status.FinishedAt = next.LastSettlement
		if !freeze {
			return nil
		}
		result, err := json.Marshal(status)
		if err != nil {
			return err
		}
		_, err = tx.NewRaw(`UPDATE scan_pipeline_run SET result=?::jsonb WHERE scan_operation_id=? AND scan_attempt=? AND result IS NULL`,
			string(result), scanID, attempt).Exec(ctx)
		return err
	})
	if err != nil {
		return ScanPipelineStatus{}, fmt.Errorf("read scan pipeline status: %w", err)
	}
	return status, nil
}

type scanPipelineSuccessorStatus struct {
	MatchingPending    int
	MatchingFailed     int
	MatchingManual     int
	PublicationPending int
	PublicationFailed  int
	PublicationManual  int
	LastSettlement     *time.Time
}

func readScanPipelineSuccessors(ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int) (scanPipelineSuccessorStatus, error) {
	// JIT compilation dominates this query's execution time for ordinary scans.
	// Keep the setting local to this transaction so pooled connections retain their defaults.
	if _, err := tx.NewRaw("SET LOCAL jit = off").Exec(ctx); err != nil {
		return scanPipelineSuccessorStatus{}, fmt.Errorf("disable jit for scan pipeline successors: %w", err)
	}
	// Use the first disposition that covers the generation, not the current
	// requested generation: future requests must not become descendants of an
	// already observed/settled request. Followups are explicitly recorded by
	// failure/stale-result handlers in their own transactions.
	const query = `WITH RECURSIVE
		scan AS (
			SELECT * FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?
		),
		requests(group_id,generation) AS (
			SELECT link.group_id,link.generation FROM scan
			JOIN scan_pipeline_match_request link USING(scan_operation_id,scan_attempt) WHERE NOT link.manual
			UNION
			SELECT followup.group_id,followup.generation FROM requests request
			LEFT JOIN LATERAL (
				SELECT generation FROM scan_pipeline_match_admission a
				WHERE a.group_id=request.group_id AND a.generation>=request.generation AND a.acknowledged_at IS NOT NULL
				ORDER BY a.generation LIMIT 1
			) ack ON true
			JOIN scan_pipeline_match_admission a ON a.group_id=request.group_id
				AND a.generation>=request.generation AND (ack.generation IS NULL OR a.generation<=ack.generation)
			JOIN scan_pipeline_match_followup followup ON followup.parent_run_id=a.run_id
		),
		dispositions AS (
			SELECT request.*,ack.generation AS acknowledged_generation,ack.acknowledged_at,COALESCE(ack.manual,false) AS manual
			FROM requests request LEFT JOIN LATERAL (
				SELECT generation,acknowledged_at,manual FROM scan_pipeline_match_admission a
				WHERE a.group_id=request.group_id AND a.generation>=request.generation AND a.acknowledged_at IS NOT NULL
				ORDER BY a.generation LIMIT 1
			) ack ON true
		),
		matching_runs AS (
			SELECT DISTINCT a.run_id FROM dispositions d JOIN scan_pipeline_match_admission a
			ON a.group_id=d.group_id AND a.generation>=d.generation
			AND (d.acknowledged_generation IS NULL OR a.generation<=d.acknowledged_generation)
			WHERE a.run_id IS NOT NULL
		),
		edges AS NOT MATERIALIZED (
			SELECT request.parent_run_id AS parent,request.apply_operation_id AS child
			FROM matching_apply_request request
			JOIN operation child ON child.id=request.apply_operation_id
			LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=request.parent_run_id
			WHERE ending.operation_id IS NULL OR child.created_at<=ending.settled_at
			UNION ALL
			SELECT parent_operation_id,operation_id FROM scan_pipeline_publication
			UNION ALL
			SELECT dependency.parent_run_id,dependency.request_id FROM matching_provider_dependency dependency
			JOIN operation child ON child.id=dependency.request_id
			LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=dependency.parent_run_id
			WHERE ending.operation_id IS NULL OR child.created_at<=ending.settled_at
		),
		work(id) AS (
			SELECT run_id FROM matching_runs
			UNION
			SELECT edge.child FROM work JOIN edges edge ON edge.parent=work.id
		),
		ops AS (
			SELECT op.id,op.kind,COALESCE(ending.stage,op.stage) AS stage,
				CASE WHEN ending.operation_id IS NULL THEN op.state ELSE 'failed' END AS state,
				GREATEST(COALESCE(ending.settled_at,run.quiesced_at,op.finished_at),parked.stopped_at) AS settled_at,
				(ending.operation_id IS NULL AND run.quiesced_at IS NULL AND op.state IN ('queued','running')) AS pending,
				(ending.operation_id IS NULL AND parked.event_id IS NOT NULL AND parked.stopped_at IS NULL) AS publication_retry_pending,
				(COALESCE(ending.manual,false) OR parked.stopped_at IS NOT NULL) AS publication_manual
			FROM work JOIN operation op USING(id) LEFT JOIN matching_run run ON run.id=op.id
			LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=op.id
			LEFT JOIN LATERAL (
				SELECT event.id AS event_id,retained.finished_at AS stopped_at
				FROM publication_reconciliation_event event
				JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=event.output_epoch
				LEFT JOIN track_publication_attempt attempt ON attempt.position_id=event.position_id AND attempt.epoch=event.output_epoch
				LEFT JOIN operation retained ON retained.id=attempt.operation_id AND retained.state='failed'
				WHERE event.operation_id=op.id AND op.stage='waiting' AND op.state='failed' AND op.safe_error=?
				  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_publication successor WHERE successor.parent_operation_id=op.id)
			) parked ON true
		),
		rechecks AS (
			SELECT recheck.id,EXISTS (
				SELECT 1 FROM matching_local_recheck_publication member
				JOIN ops ON ops.id=member.operation_id
				WHERE member.recheck_id=recheck.id AND member.committed_at IS NULL AND ops.state='failed'
			) AS manual
			FROM matching_runs JOIN matching_local_recheck recheck ON recheck.local_apply_operation_id=matching_runs.run_id
		),
		albums AS (
			SELECT COALESCE(album.completed_at, CASE WHEN NOT dependency.owned THEN job.finalized_at END) AS settled_at,
				(album.completed_at IS NULL AND (dependency.owned OR
					COALESCE(job.state NOT IN ('completed','discarded','cancelled'), request.apply_operation_id IS NOT NULL))) AS pending,
				(album.failed OR (album.completed_at IS NULL AND NOT dependency.owned
					AND COALESCE(job.state IN ('discarded','cancelled'), false))) AS failed
			FROM work JOIN scan_pipeline_album album ON album.apply_operation_id=work.id
			LEFT JOIN publication_automatic_album request USING(apply_operation_id)
			LEFT JOIN river_job job ON job.id=album.job_id
			CROSS JOIN LATERAL (SELECT request.discography_owner IS NOT NULL OR request.artwork_job_id IS NOT NULL
				OR COALESCE(jsonb_path_exists(request.scope, '$[*].prerequisites'), false) AS owned) dependency
		),
		manual_groups AS (
			SELECT group_id FROM dispositions WHERE manual
			UNION SELECT link.group_id FROM scan JOIN scan_pipeline_match_request link USING(scan_operation_id,scan_attempt) WHERE link.manual
			UNION SELECT review.group_id FROM matching_runs JOIN scan_pipeline_match_review review USING(run_id)
			UNION SELECT target.group_id FROM ops JOIN matching_run_target target ON target.run_id=ops.id WHERE ops.stage='manual_review'
			UNION SELECT request.group_id FROM ops JOIN matching_apply_request request ON request.apply_operation_id=ops.id WHERE ops.stage='review_required'
		)
		SELECT
			(SELECT count(*) FROM dispositions WHERE acknowledged_at IS NULL) +
			(SELECT count(*) FROM ops WHERE kind NOT IN ('publication_reconcile_v1','publish_track_v1') AND pending) +
			(SELECT count(*) FROM rechecks WHERE NOT manual)
				AS matching_pending,
			(SELECT count(*) FROM ops WHERE kind NOT IN ('publication_reconcile_v1','publish_track_v1') AND state='failed') AS matching_failed,
			(SELECT count(*) FROM manual_groups) AS matching_manual,
			(SELECT count(*) FROM ops WHERE kind IN ('publication_reconcile_v1','publish_track_v1') AND (pending OR publication_retry_pending)) +
			(SELECT count(*) FROM albums WHERE pending) AS publication_pending,
			(SELECT count(*) FROM ops WHERE kind IN ('publication_reconcile_v1','publish_track_v1') AND state='failed' AND stage<>'waiting') +
			(SELECT count(*) FROM albums WHERE failed) AS publication_failed,
			(SELECT count(*) FROM ops WHERE publication_manual) +
			(SELECT count(*) FROM rechecks WHERE manual) AS publication_manual,
			GREATEST(scan.scan_finished_at,scan.grouped_at,
				(SELECT max(GREATEST(link.settled_at,analysis.finished_at)) FROM scan_pipeline_analysis link
				 LEFT JOIN operation analysis ON analysis.id=link.operation_id
				 WHERE link.scan_operation_id=scan.scan_operation_id AND link.scan_attempt=scan.scan_attempt),
				(SELECT max(acknowledged_at) FROM dispositions),
				(SELECT max(settled_at) FROM ops),
				(SELECT max(settled_at) FROM matching_runs JOIN scan_pipeline_recheck_completion ON parent_run_id=matching_runs.run_id),
				(SELECT max(settled_at) FROM albums)) AS last_settlement
		FROM scan`
	var status scanPipelineSuccessorStatus
	err := tx.NewRaw(query, scanID, attempt, PublicationReconciliationBusyAttemptReason).Scan(ctx, &status)
	return status, err
}
