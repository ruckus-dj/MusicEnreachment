package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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

type ScanPipelineArtworkFailureReason string

const ScanPipelineAutomaticAlbumCoverUnavailable ScanPipelineArtworkFailureReason = "automatic_album_cover_unavailable"

type ScanPipelineArtworkFailure struct {
	Reason    ScanPipelineArtworkFailureReason `json:"reason"`
	ReleaseID uuid.UUID                        `json:"release_id"`
}

const maxScanPipelineArtworkFailures = 10

type ScanPipelineLyricsFailureReason string

const ScanPipelineAutomaticAlbumLyricsUnavailable ScanPipelineLyricsFailureReason = "automatic_album_lyrics_unavailable"

type ScanPipelineLyricsFailure struct {
	Reason    ScanPipelineLyricsFailureReason `json:"reason"`
	ReleaseID uuid.UUID                       `json:"release_id"`
}

const maxScanPipelineLyricsFailures = 10
const maxScanPipelinePublicationManualFailures = 10

var errInvalidScanPipelineResult = errors.New("invalid frozen scan pipeline result")

type ScanPipelineCompletionState string

const (
	ScanPipelineCompletionPending  ScanPipelineCompletionState = "pending"
	ScanPipelineCompletionBlocked  ScanPipelineCompletionState = "blocked"
	ScanPipelineCompletionUnproven ScanPipelineCompletionState = "unproven"
	ScanPipelineCompletionComplete ScanPipelineCompletionState = "complete"
)

// ScanPipelineStatus reports automatic work for one scan attempt, rather than
// everything currently queued on its source root. ScanFinishedAt is the
// enumeration receipt; FinishedAt requires separate automatic settlement.
type ScanPipelineStatus struct {
	ScanPipelineAnalysisStatus
	Matching                 ScanPipelineStageStatus
	Publication              ScanPipelineStageStatus
	ArtworkFailures          []ScanPipelineArtworkFailure           `json:",omitempty"`
	ArtworkFailuresTruncated bool                                   `json:",omitempty"`
	LyricsFailures           []ScanPipelineLyricsFailure            `json:",omitempty"`
	LyricsFailuresTruncated  bool                                   `json:",omitempty"`
	ManualFailures           []ScanPipelinePublicationManualFailure `json:",omitempty"`
	ManualFailuresTruncated  bool                                   `json:",omitempty"`
	FinishedAt               *time.Time
	LastNewPublicationAt     *time.Time                  `json:",omitempty"`
	CompletionState          ScanPipelineCompletionState `json:",omitempty"`
	// Frozen marks a complete result persisted for this attempt.
	Frozen bool `json:"-"`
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
		var err error
		status, err = readScanPipelineStatusTx(ctx, tx, scanID, attempt, freeze)
		return err
	})
	if err != nil {
		return ScanPipelineStatus{}, fmt.Errorf("read scan pipeline status: %w", err)
	}
	return status, nil
}

func readScanPipelineStatusTx(ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int, freeze bool) (ScanPipelineStatus, error) {
	return readScanPipelineStatusWithWorkload(ctx, tx, scanID, attempt, freeze, nil)
}

func readScanPipelineStatusWithWorkload(
	ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int, freeze bool, workload *scanPipelineWorkloadEvidence,
) (ScanPipelineStatus, error) {
	var status ScanPipelineStatus
	var stored sql.NullString
	if err := tx.NewRaw(`SELECT result::text FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?`,
		scanID, attempt).Scan(ctx, &stored); err != nil {
		return status, err
	}
	if stored.Valid {
		if err := json.Unmarshal([]byte(stored.String), &status); err != nil {
			return ScanPipelineStatus{}, fmt.Errorf("%w: %w", errInvalidScanPipelineResult, err)
		}
		// Only the original terminal snapshot proves settlement. Later work
		// cannot repair missing or contradictory evidence in a stored result.
		if status.CompletionState != ScanPipelineCompletionComplete ||
			status.StartedAt.IsZero() || status.ScanFinishedAt == nil || status.ScanFinishedAt.IsZero() ||
			status.FinishedAt == nil || status.FinishedAt.Before(*status.ScanFinishedAt) ||
			(status.LastNewPublicationAt != nil && status.FinishedAt.Before(*status.LastNewPublicationAt)) ||
			status.GroupingPending || status.ActiveAnalysisOperations != 0 || status.Pending != 0 ||
			status.Matching.Pending != 0 || status.Publication.Pending != 0 {
			return ScanPipelineStatus{}, errInvalidScanPipelineResult
		}
		status.Frozen = true
		return status, nil
	}
	analysis, err := readScanPipelineAnalysisStatus(ctx, tx, scanID, attempt)
	if err != nil {
		return status, err
	}
	next, err := readScanPipelineSuccessors(ctx, tx, scanID, attempt)
	if err != nil {
		return status, err
	}
	if workload == nil {
		evidence, err := readScanPipelineSettlementWorkload(ctx, tx, scanID, attempt)
		if err != nil {
			return status, err
		}
		workload = &evidence
	}
	state := scanPipelineCompletion(analysis, next, *workload)
	status.ScanPipelineAnalysisStatus = analysis
	status.CompletionState = state
	status.LastNewPublicationAt, err = readScanPipelinePublicationResultTx(ctx, tx, scanID, attempt)
	if err != nil {
		return status, err
	}
	status.Matching = ScanPipelineStageStatus{Pending: next.MatchingPending, TerminalErrors: next.MatchingFailed, ManualRequired: next.MatchingManual}
	status.Publication = ScanPipelineStageStatus{Pending: next.PublicationPending, TerminalErrors: next.PublicationFailed, ManualRequired: next.PublicationManual}
	status.ArtworkFailures = next.ArtworkFailures
	if len(status.ArtworkFailures) > maxScanPipelineArtworkFailures {
		status.ArtworkFailures = status.ArtworkFailures[:maxScanPipelineArtworkFailures]
		status.ArtworkFailuresTruncated = true
	}
	status.LyricsFailures = next.LyricsFailures
	if len(status.LyricsFailures) > maxScanPipelineLyricsFailures {
		status.LyricsFailures = status.LyricsFailures[:maxScanPipelineLyricsFailures]
		status.LyricsFailuresTruncated = true
	}
	status.ManualFailures = next.ManualFailures
	if len(status.ManualFailures) > maxScanPipelinePublicationManualFailures {
		status.ManualFailures = status.ManualFailures[:maxScanPipelinePublicationManualFailures]
		status.ManualFailuresTruncated = true
	}
	if state != ScanPipelineCompletionComplete {
		return status, nil
	}
	status.FinishedAt = next.LastSettlement
	// A publish operation can use its transaction's start time as its finish;
	// actual generation settlement cannot precede the durable receipt.
	if status.LastNewPublicationAt != nil && status.LastNewPublicationAt.After(*status.FinishedAt) {
		status.FinishedAt = status.LastNewPublicationAt
	}
	if !freeze {
		return status, nil
	}
	result, err := json.Marshal(status)
	if err != nil {
		return status, err
	}
	updated, err := tx.NewRaw(`UPDATE scan_pipeline_run SET result=?::jsonb WHERE scan_operation_id=? AND scan_attempt=? AND result IS NULL`,
		string(result), scanID, attempt).Exec(ctx)
	if err != nil {
		return status, err
	}
	rows, err := updated.RowsAffected()
	status.Frozen = rows == 1
	return status, err
}

func readScanPipelineSettlementWorkload(ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int) (scanPipelineWorkloadEvidence, error) {
	var asOf time.Time
	if err := tx.NewRaw("SELECT statement_timestamp()").Scan(ctx, &asOf); err != nil {
		return scanPipelineWorkloadEvidence{}, fmt.Errorf("read scan pipeline settlement clock: %w", err)
	}
	// Settlement is independent of historical-only error projections. Read
	// the same exact workload facts without deriving those error counters.
	return readScanPipelineWorkload(ctx, tx, scanID, attempt, asOf, ScanPipelineCurrentErrors{})
}

func scanPipelineCompletion(analysis ScanPipelineAnalysisStatus, next scanPipelineSuccessorStatus, workload scanPipelineWorkloadEvidence) ScanPipelineCompletionState {
	for _, stage := range workload.stages {
		if stage.Blocked != 0 {
			return ScanPipelineCompletionBlocked
		}
	}
	// Unknown automatic obligations can be omitted from the workload
	// entirely. An older scan's enumeration and historical analysis errors
	// without evidence of an ongoing retry have independent receipts.
	if workload.automaticScopeUnknown {
		return ScanPipelineCompletionUnproven
	}
	for _, stage := range workload.stages {
		if stage.Active != 0 || stage.Ready != 0 || stage.WaitingDependency != 0 || stage.Delayed != 0 {
			return ScanPipelineCompletionPending
		}
	}
	// Unmapped automatic work does not contribute to the displayed position
	// count, but still requires a terminal receipt before settlement.
	if analysis.ScanFinishedAt == nil || analysis.GroupingPending || analysis.Pending != 0 ||
		analysis.ActiveAnalysisOperations != 0 || next.MatchingPending != 0 || next.PublicationWorkPending {
		return ScanPipelineCompletionPending
	}
	if next.LastSettlement == nil {
		return ScanPipelineCompletionUnproven
	}
	return ScanPipelineCompletionComplete
}

type scanPipelineSuccessorStatus struct {
	MatchingPending        int
	MatchingFailed         int
	MatchingManual         int
	PublicationPending     int
	PublicationWorkPending bool
	PublicationFailed      int
	PublicationManual      int
	ArtworkFailures        []ScanPipelineArtworkFailure           `bun:"artwork_failures,type:jsonb"`
	LyricsFailures         []ScanPipelineLyricsFailure            `bun:"lyrics_failures,type:jsonb"`
	ManualFailures         []ScanPipelinePublicationManualFailure `bun:"manual_failures,type:jsonb"`
	LastSettlement         *time.Time
}

const scanPipelineRequestAckJoin = `LEFT JOIN LATERAL (
	SELECT a.generation,a.acknowledged_at,a.manual FROM scan_pipeline_match_admission a
	WHERE a.group_id=request.group_id AND a.generation>=request.generation AND a.acknowledged_at IS NOT NULL
	ORDER BY a.generation LIMIT 1
) ack ON true`

// Use the first disposition covering a request's generation. New requests are
// not descendants unless an explicit followup links them. The end markers bound
// lineage only; callers decide separately how to read the operations' state.
const scanPipelineSuccessorLineageSQL = `
		requests(scan_operation_id,scan_attempt,group_id,generation) AS (
			SELECT link.scan_operation_id,link.scan_attempt,link.group_id,link.generation FROM scan
			JOIN scan_pipeline_match_request link USING(scan_operation_id,scan_attempt) WHERE NOT link.manual
		UNION
		SELECT request.scan_operation_id,request.scan_attempt,followup.group_id,followup.generation FROM requests request
		` + scanPipelineRequestAckJoin + `
			JOIN scan_pipeline_match_admission a ON a.group_id=request.group_id
				AND a.generation>=request.generation AND (ack.generation IS NULL OR a.generation<=ack.generation)
			JOIN scan_pipeline_match_followup followup ON followup.parent_run_id=a.run_id
		),
	dispositions AS (
		SELECT request.*,ack.generation AS acknowledged_generation,ack.acknowledged_at,COALESCE(ack.manual,false) AS manual
		FROM requests request
		` + scanPipelineRequestAckJoin + `
		),
		matching_runs AS (
			SELECT DISTINCT d.scan_operation_id,d.scan_attempt,a.run_id FROM dispositions d JOIN scan_pipeline_match_admission a
			ON a.group_id=d.group_id AND a.generation>=d.generation
			AND (d.acknowledged_generation IS NULL OR a.generation<=d.acknowledged_generation)
			WHERE a.run_id IS NOT NULL
		),
		lineage_operations AS NOT MATERIALIZED (
			SELECT id,kind,state,stage,created_at,finished_at FROM operation
			UNION ALL
			SELECT operation_id,kind,'succeeded',stage,created_at,finished_at FROM operation_completion_receipt
		),
		edges AS NOT MATERIALIZED (
			SELECT request.parent_run_id AS parent,request.apply_operation_id AS child
			FROM matching_apply_request request
			JOIN lineage_operations child ON child.id=request.apply_operation_id
			LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=request.parent_run_id
			WHERE ending.operation_id IS NULL OR child.created_at<=ending.settled_at
			UNION ALL
			SELECT parent_operation_id,operation_id FROM scan_pipeline_publication
			UNION ALL
			SELECT dependency.parent_run_id,dependency.request_id FROM matching_provider_dependency dependency
			JOIN lineage_operations child ON child.id=dependency.request_id
			LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=dependency.parent_run_id
			WHERE ending.operation_id IS NULL OR child.created_at<=ending.settled_at
		),
		work(scan_operation_id,scan_attempt,id) AS (
			SELECT scan_operation_id,scan_attempt,run_id FROM matching_runs
			UNION
			SELECT work.scan_operation_id,work.scan_attempt,edge.child FROM work JOIN edges edge ON edge.parent=work.id
		)`

func readScanPipelineSuccessors(ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int) (scanPipelineSuccessorStatus, error) {
	// JIT compilation dominates this query's execution time for ordinary scans.
	// Keep the setting local to this transaction so pooled connections retain their defaults.
	if _, err := tx.NewRaw("SET LOCAL jit = off").Exec(ctx); err != nil {
		return scanPipelineSuccessorStatus{}, fmt.Errorf("disable jit for scan pipeline successors: %w", err)
	}
	// Count a failed matching operation once, except for provider failures
	// accounted for by a parent failure or an exact recording-use receipt.
	const query = `WITH RECURSIVE
		scan AS (
			SELECT * FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?
		),` + scanPipelineSuccessorLineageSQL + `,
		ops AS (
			SELECT op.id,op.kind,COALESCE(ending.stage,op.stage) AS stage,
				CASE WHEN ending.operation_id IS NULL THEN op.state ELSE 'failed' END AS state,
				COALESCE(ending.settled_at,op.finished_at) AS finished_at,
				COALESCE(ending.settled_at,run.quiesced_at,op.finished_at) AS settled_at,
				(ending.operation_id IS NULL AND run.quiesced_at IS NULL AND op.state IN ('queued','running')) AS pending,
				COALESCE(ending.manual,false) AS publication_manual
			FROM work JOIN lineage_operations op USING(id) LEFT JOIN matching_run run ON run.id=op.id
			LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=op.id
		),
		publication_requests AS (
			SELECT request.position_id,request.output_epoch,
				request.settled_at,
				(request.settled_at IS NULL AND ns.singleton IS TRUE) AS pending,
				request.manual
			FROM work JOIN scan_pipeline_publication_request request ON request.parent_operation_id=work.id
			LEFT JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=request.output_epoch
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
					AND COALESCE(job.state IN ('discarded','cancelled'), false))) AS failed,
				album.artwork_failure_reason,album.artwork_failure_release_id,album.lyrics_failure_release_id,
				album.manual_failure_reason,album.manual_failure_release_id,album.manual_failure_position_id,
				request.scope,request.output_epoch,request.apply_operation_id,request.album_delivery,scope_state.initialized
			FROM work JOIN scan_pipeline_album album ON album.apply_operation_id=work.id
			LEFT JOIN publication_automatic_album request USING(apply_operation_id)
			LEFT JOIN river_job job ON job.id=album.job_id
			CROSS JOIN LATERAL (
				SELECT (EXISTS (SELECT 1 FROM publication_automatic_album_position p
					WHERE p.apply_operation_id=request.apply_operation_id AND p.album_delivery=request.album_delivery AND NOT p.done)
					OR EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position p
						WHERE p.apply_operation_id=request.apply_operation_id AND p.album_delivery=request.album_delivery)) AS initialized
			) scope_state
			CROSS JOIN LATERAL (SELECT scope_state.initialized
				OR EXISTS (SELECT 1 FROM publication_automatic_album_position p WHERE p.apply_operation_id=request.apply_operation_id AND p.done)
				OR EXISTS (SELECT 1 FROM publication_automatic_album_lyrics_demand d
					WHERE d.apply_operation_id=request.apply_operation_id AND d.album_delivery=request.album_delivery AND d.demanded)
				OR EXISTS (SELECT 1 FROM publication_automatic_album_cover_demand d
					WHERE d.apply_operation_id=request.apply_operation_id AND d.album_delivery=request.album_delivery) AS owned) dependency
		),
		pending_publication_ops AS (
			SELECT id FROM ops WHERE kind='publish_track_v1' AND pending
		),
		pending_publication_positions(position_id,output_epoch) AS (
			SELECT position_id,output_epoch FROM publication_requests WHERE pending
			UNION ALL
			SELECT attempt.position_id,attempt.epoch FROM pending_publication_ops op
			JOIN track_publication_attempt attempt ON attempt.operation_id=op.id
			UNION ALL
			SELECT (pos->>'position_id')::uuid,album.output_epoch FROM albums album
			CROSS JOIN LATERAL jsonb_array_elements(album.scope) pos
			LEFT JOIN publication_automatic_album_position p ON p.apply_operation_id=album.apply_operation_id
				AND p.position_id=(pos->>'position_id')::uuid AND (p.done OR p.album_delivery=album.album_delivery)
			LEFT JOIN publication_automatic_album_legacy_position legacy ON legacy.apply_operation_id=album.apply_operation_id
				AND legacy.album_delivery=album.album_delivery AND legacy.position_id=(pos->>'position_id')::uuid
			WHERE album.pending AND (NOT album.initialized OR legacy.position_id IS NOT NULL OR p.position_id IS NOT NULL)
				AND NOT COALESCE(legacy.done,false)
				AND NOT COALESCE(p.done,false)
				AND NOT EXISTS (SELECT 1 FROM track_publication current
					WHERE current.position_id=(pos->>'position_id')::uuid AND current.epoch=album.output_epoch)
		),
		manual_groups AS (
			SELECT group_id FROM dispositions WHERE manual
			UNION SELECT link.group_id FROM scan JOIN scan_pipeline_match_request link USING(scan_operation_id,scan_attempt) WHERE link.manual
			UNION SELECT review.group_id FROM matching_runs JOIN scan_pipeline_match_review review USING(run_id)
			UNION SELECT target.group_id FROM ops JOIN matching_run_target target ON target.run_id=ops.id WHERE ops.stage='manual_review'
			UNION SELECT request.group_id FROM ops JOIN matching_apply_request request ON request.apply_operation_id=ops.id WHERE ops.stage='review_required'
		),
		artwork_failures AS (
			SELECT DISTINCT artwork_failure_reason AS reason,artwork_failure_release_id AS release_id
			FROM albums WHERE artwork_failure_reason IS NOT NULL
			ORDER BY artwork_failure_release_id,artwork_failure_reason LIMIT ?
		),
		lyrics_failures AS (
			SELECT DISTINCT ?::text AS reason,lyrics_failure_release_id AS release_id
			FROM albums WHERE lyrics_failure_release_id IS NOT NULL
			ORDER BY lyrics_failure_release_id LIMIT ?
		),
		manual_failures AS (
			SELECT DISTINCT manual_failure_reason AS reason,manual_failure_release_id AS release_id,manual_failure_position_id AS position_id
			FROM albums WHERE manual_failure_reason IS NOT NULL
			ORDER BY release_id,position_id,reason LIMIT ?
		)
		SELECT
			(SELECT count(*) FROM dispositions WHERE acknowledged_at IS NULL) +
			(SELECT count(*) FROM ops WHERE kind <> 'publish_track_v1' AND pending) +
			(SELECT count(*) FROM rechecks WHERE NOT manual)
				AS matching_pending,
			(SELECT count(*) FROM ops child
				WHERE child.kind <> 'publish_track_v1' AND child.state='failed'
					  AND NOT EXISTS (
						SELECT 1 FROM matching_provider_dependency dependency
						JOIN ops parent ON parent.id=dependency.parent_run_id
						WHERE dependency.request_id=child.id AND dependency.terminal_outcome='failed'
						  AND parent.kind='matching_evaluation_v1' AND parent.state='failed'
						  AND dependency.parent_failure_at=parent.finished_at
						  AND child.finished_at<=dependency.settled_at
						  AND dependency.settled_at<=parent.finished_at
					  )
					  AND NOT (child.kind='provider_recording_lookup' AND EXISTS (
						SELECT 1 FROM matching_provider_dependency dependency
						JOIN ops parent ON parent.id=dependency.parent_run_id
						WHERE dependency.request_id=child.id AND dependency.terminal_outcome='failed'
						  AND parent.kind='matching_evaluation_v1' AND dependency.current_calculation_recording_used
						  AND child.finished_at<=dependency.settled_at
					  ))
				) AS matching_failed,
			(SELECT count(*) FROM manual_groups) AS matching_manual,
			(SELECT count(DISTINCT local_position.id) FROM pending_publication_positions pending
			 JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=pending.output_epoch
			 JOIN release_track local_position ON local_position.id=pending.position_id) AS publication_pending,
			(EXISTS (SELECT 1 FROM publication_requests WHERE pending) OR
			 EXISTS (SELECT 1 FROM pending_publication_ops) OR EXISTS (SELECT 1 FROM albums WHERE pending))
				AS publication_work_pending,
			(SELECT count(*) FROM ops WHERE kind='publish_track_v1' AND state='failed' AND stage NOT IN ('waiting','retired')) +
			(SELECT count(*) FROM albums WHERE failed) AS publication_failed,
			(SELECT count(*) FROM ops WHERE publication_manual) +
				(SELECT count(DISTINCT position_id) FROM publication_requests WHERE manual) +
				(SELECT count(*) FROM rechecks WHERE manual) +
				(SELECT count(DISTINCT manual_failure_position_id) FROM albums WHERE manual_failure_reason IS NOT NULL) AS publication_manual,
			(SELECT jsonb_agg(to_jsonb(failure) ORDER BY release_id,reason) FROM artwork_failures failure) AS artwork_failures,
			(SELECT jsonb_agg(to_jsonb(failure) ORDER BY release_id) FROM lyrics_failures failure) AS lyrics_failures,
			(SELECT jsonb_agg(to_jsonb(failure) ORDER BY release_id,position_id,reason) FROM manual_failures failure) AS manual_failures,
			GREATEST(scan.scan_finished_at,scan.grouped_at,
				(SELECT max(GREATEST(link.settled_at,analysis.finished_at)) FROM scan_pipeline_analysis link
				 LEFT JOIN lineage_operations analysis ON analysis.id=link.operation_id
				 WHERE link.scan_operation_id=scan.scan_operation_id AND link.scan_attempt=scan.scan_attempt),
				(SELECT max(acknowledged_at) FROM dispositions),
				(SELECT max(settled_at) FROM ops),
				(SELECT max(settled_at) FROM publication_requests),
				(SELECT max(settled_at) FROM matching_runs JOIN scan_pipeline_recheck_completion ON parent_run_id=matching_runs.run_id),
				(SELECT max(settled_at) FROM albums)) AS last_settlement
		FROM scan`
	var status scanPipelineSuccessorStatus
	err := tx.NewRaw(query, scanID, attempt, maxScanPipelineArtworkFailures+1,
		ScanPipelineAutomaticAlbumLyricsUnavailable, maxScanPipelineLyricsFailures+1, maxScanPipelinePublicationManualFailures+1).Scan(ctx, &status)
	return status, err
}
