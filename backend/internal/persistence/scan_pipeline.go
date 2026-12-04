package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// scanPipelineRetainedMemberWitnessSQL identifies automatic groups with a
// current, unlinked member in the scanned inventory. The parameters are the
// root ID and the just-applied scan generation.
const scanPipelineRetainedMemberWitnessSQL = `SELECT DISTINCT groups.id AS group_id
	FROM incoming_group_member_location member
	JOIN source_location location ON location.id=member.location_id
		AND location.source_root_id=member.source_root_id
		AND location.relative_path=member.relative_path
		AND location.size_bytes=member.size_bytes AND location.mtime=member.mtime
		AND location.source_root_id=?
		AND location.last_seen_scan_generation=?
	JOIN source_root root ON root.id=location.source_root_id
		AND root.configured_path=member.configured_path AND root.inventory_path=member.inventory_path
	LEFT JOIN source_analysis_work work ON work.current_location_id=location.id AND work.location_id=location.id
		AND work.invalidated_at IS NULL
		AND work.source_root_id=root.id AND work.configured_path=root.configured_path AND work.inventory_path=root.inventory_path
		AND work.relative_path=location.relative_path AND work.size_bytes=location.size_bytes AND work.mtime=location.mtime
	LEFT JOIN source_analysis_step sha ON sha.work_id=work.id AND sha.step='sha256' AND sha.state='succeeded'
	JOIN incoming_group groups ON groups.id=member.group_id
	LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=groups.id
	WHERE groups.manual=false AND COALESCE(authority.mode,'automatic')='automatic'
		AND member.work_id=COALESCE(work.id,location.id)
		AND member.variant_id=COALESCE(sha.success_sha_variant_id,work.id,location.id)
		AND NOT EXISTS (SELECT 1 FROM incoming_group_member_location witness
			JOIN source_work_variant_identity identity ON identity.work_id=witness.work_id
			JOIN track_source link ON link.media_variant_id=identity.media_variant_id
			WHERE witness.group_id=member.group_id AND witness.variant_id=member.variant_id)`

// recordScanPipelineInventory shares existing work rather than admitting it.
// A completed step in a previous scan is neither queued nor counted again.
func recordScanPipelineInventory(ctx context.Context, tx bun.IDB, scan *Operation, rootID uuid.UUID, generation int64, inventoryChanged, groupingPending bool) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_analysis (scan_operation_id, scan_attempt, work_id, step, operation_id, outcome, settled_at)
		SELECT run.scan_operation_id, run.scan_attempt, work.id, step.step, execution.id,
			CASE WHEN step.state='not_requested' THEN 'skipped' END,
			CASE WHEN step.state='not_requested' THEN clock_timestamp() END
		FROM scan_pipeline_run run
		JOIN source_location loc ON loc.source_root_id=? AND loc.last_seen_scan_generation=?
		JOIN source_analysis_work work ON work.current_location_id=loc.id AND work.invalidated_at IS NULL
		JOIN source_analysis_step step ON step.work_id=work.id
		LEFT JOIN operation execution ON execution.id=step.execution_operation_id
		LEFT JOIN operation previous ON previous.id=step.last_operation_id
		WHERE run.scan_operation_id=? AND run.scan_attempt=?
		  AND (
			(step.state='not_requested' AND work.origin_scan_operation_id=run.scan_operation_id)
			OR (step.state IN ('pending', 'queued', 'running') AND (
				COALESCE(execution.source_analysis_mode, step.input_snapshot->>'mode', 'batch')='batch'
				OR (execution.id IS NULL AND previous.source_analysis_mode='batch' AND previous.stage='recovered')
				OR EXISTS (SELECT 1 FROM scan_pipeline_analysis shared
					WHERE shared.work_id=work.id AND shared.step=step.step AND shared.outcome IS NULL)
			))
		  )
		ON CONFLICT DO NOTHING`, rootID, generation, scan.ID, scan.Attempt).Exec(ctx); err != nil {
		return fmt.Errorf("attribute analysis to scan pipeline: %w", err)
	}
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_folder(scan_operation_id,scan_attempt,root_id,folder)
		SELECT DISTINCT link.scan_operation_id, link.scan_attempt, work.source_root_id, regexp_replace(work.relative_path,'[^/]+$','')
		FROM scan_pipeline_analysis link JOIN source_analysis_work work ON work.id=link.work_id
		WHERE link.scan_operation_id=? AND link.scan_attempt=?
		ON CONFLICT DO NOTHING`, scan.ID, scan.Attempt).Exec(ctx); err != nil {
		return fmt.Errorf("attribute analysis folders to scan pipeline: %w", err)
	}
	// Share already-outstanding requests on retained members even if analysis
	// in another folder is still running. Changed inventories with recorded
	// affected folders continue to use the grouping pass for attribution.
	if _, err := tx.NewRaw(`WITH retained AS (`+scanPipelineRetainedMemberWitnessSQL+`)
		INSERT INTO scan_pipeline_match_request
		(scan_operation_id,scan_attempt,group_id,generation,manual)
		SELECT run.scan_operation_id,run.scan_attempt,retained.group_id,request.requested_generation,false
		FROM scan_pipeline_run run
		CROSS JOIN retained
		JOIN incoming_matching_generation request ON request.group_id=retained.group_id
		WHERE run.scan_operation_id=? AND run.scan_attempt=?
			AND request.requested_generation>request.reconciled_generation
			AND (NOT ? OR (
				NOT EXISTS (SELECT 1 FROM scan_pipeline_analysis analysis
					WHERE analysis.scan_operation_id=run.scan_operation_id AND analysis.scan_attempt=run.scan_attempt)
				AND NOT EXISTS (SELECT 1 FROM scan_pipeline_folder folder
					WHERE folder.scan_operation_id=run.scan_operation_id AND folder.scan_attempt=run.scan_attempt)
			))
		ON CONFLICT DO NOTHING`, rootID, generation, scan.ID, scan.Attempt, inventoryChanged).Exec(ctx); err != nil {
		return fmt.Errorf("attribute retained inventory matching requests to scan pipeline: %w", err)
	}
	if groupingPending {
		if !inventoryChanged {
			// A previous predecessor may have dirtied grouping before this scan
			// applied. New groups are not yet visible to the retained-member join;
			// let the pending refresh attribute them using this root's folders.
			if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_folder (scan_operation_id,scan_attempt,root_id,folder)
				SELECT DISTINCT run.scan_operation_id,run.scan_attempt,location.source_root_id,regexp_replace(location.relative_path,'[^/]+$','')
				FROM scan_pipeline_run run
				JOIN source_location location ON location.source_root_id=? AND location.last_seen_scan_generation=?
				WHERE run.scan_operation_id=? AND run.scan_attempt=? ON CONFLICT DO NOTHING`,
				rootID, generation, scan.ID, scan.Attempt).Exec(ctx); err != nil {
				return fmt.Errorf("attribute retained inventory grouping folders to scan pipeline: %w", err)
			}
		}
		if _, err := tx.NewRaw(`UPDATE scan_pipeline_run SET grouping_pending=true
			WHERE scan_operation_id=? AND scan_attempt=?`, scan.ID, scan.Attempt).Exec(ctx); err != nil {
			return fmt.Errorf("attribute grouping to scan pipeline: %w", err)
		}
	}
	return nil
}

func recordScanPipelineScanFinished(ctx context.Context, tx bun.IDB, scan *Operation) error {
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_run SET scan_finished_at=?, scan_safe_error=?
		WHERE scan_operation_id=? AND scan_attempt=?`, scan.FinishedAt, scan.SafeError, scan.ID, scan.Attempt).Exec(ctx); err != nil {
		return fmt.Errorf("record scan pipeline scan outcome: %w", err)
	}
	return nil
}

func bindScanPipelineAnalysis(ctx context.Context, tx bun.IDB, operationID uuid.UUID) error {
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_analysis link SET operation_id=?
		FROM source_analysis_step step WHERE step.execution_operation_id=? AND link.outcome IS NULL
		AND step.work_id=link.work_id AND step.step=link.step`, operationID, operationID).Exec(ctx); err != nil {
		return fmt.Errorf("bind scan pipeline analysis operation: %w", err)
	}
	return nil
}

func settleScanPipelineAnalysisOperation(ctx context.Context, tx bun.IDB, operationID uuid.UUID) error {
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_analysis link SET outcome=step.state, safe_error=step.safe_error, settled_at=clock_timestamp()
		FROM source_analysis_step step WHERE link.operation_id=? AND link.outcome IS NULL
		AND step.work_id=link.work_id AND step.step=link.step AND step.state IN ('succeeded', 'failed', 'skipped')`,
		operationID).Exec(ctx); err != nil {
		return fmt.Errorf("settle scan pipeline analysis operation: %w", err)
	}
	return nil
}

func preserveScanPipelineOperationEnd(ctx context.Context, tx bun.IDB, operation *Operation) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at)
		VALUES(?,?,?) ON CONFLICT DO NOTHING`, operation.ID, operation.Stage, operation.FinishedAt).Exec(ctx); err != nil {
		return fmt.Errorf("preserve terminal automatic operation before explicit retry: %w", err)
	}
	return nil
}

func completeScanPipelineGrouping(ctx context.Context, tx bun.IDB) error {
	// Producers mark grouping pending and share an existing dirty revision under
	// the same lock as this refresh. This cannot clear a later invalidation.
	if _, err := tx.NewRaw(`WITH refresh AS (
		UPDATE scan_pipeline_run SET grouping_pending=false,grouped_at=clock_timestamp() WHERE grouping_pending
		RETURNING scan_operation_id,scan_attempt
	) UPDATE scan_pipeline_folder folder SET pending=false FROM refresh
	WHERE folder.scan_operation_id=refresh.scan_operation_id AND folder.scan_attempt=refresh.scan_attempt AND folder.pending`).Exec(ctx); err != nil {
		return fmt.Errorf("complete scan pipeline grouping: %w", err)
	}
	return nil
}

// recordScanPipelineAffectedLocation retains the old folder for an inventory
// deletion or replacement, even if no analysis will run for that location.
func recordScanPipelineAffectedLocation(ctx context.Context, tx bun.IDB, scan *Operation, location SourceLocation) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_folder(scan_operation_id,scan_attempt,root_id,folder)
		SELECT scan_operation_id,scan_attempt,?,regexp_replace(?,'[^/]+$','')
		FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?
		ON CONFLICT DO NOTHING`, location.SourceRootID, location.RelativePath, scan.ID, scan.Attempt).Exec(ctx); err != nil {
		return fmt.Errorf("record changed scan pipeline folder: %w", err)
	}
	return nil
}

// ScanPipelineAnalysisStatus reports scan, analysis and grouping for one scan
// attempt. It does not report completion of the full automatic pipeline.
type ScanPipelineAnalysisStatus struct {
	StartedAt                time.Time
	ScanFinishedAt           *time.Time
	ScanSafeError            *string
	GroupingPending          bool
	ActiveAnalysisOperations int
	Pending                  int
	Failed                   int
	Succeeded                int
	Skipped                  int
	Superseded               int
}

// ReadScanPipelineAnalysisStatus reads all counts in the same database snapshot.
func (repository *SourceInventoryRepository) ReadScanPipelineAnalysisStatus(ctx context.Context, scanID uuid.UUID, attempt int) (ScanPipelineAnalysisStatus, error) {
	return readScanPipelineAnalysisStatus(ctx, repository.db, scanID, attempt)
}

func readScanPipelineAnalysisStatus(ctx context.Context, db bun.IDB, scanID uuid.UUID, attempt int) (ScanPipelineAnalysisStatus, error) {
	var status ScanPipelineAnalysisStatus
	err := db.NewRaw(`SELECT run.started_at, run.scan_finished_at, run.scan_safe_error, run.grouping_pending,
		COUNT(DISTINCT execution.id) FILTER (WHERE execution.state IN ('queued','running')) AS active_analysis_operations,
		COUNT(*) FILTER (WHERE link.work_id IS NOT NULL AND link.outcome IS NULL) AS pending,
		COUNT(*) FILTER (WHERE link.outcome='failed') AS failed,
		COUNT(*) FILTER (WHERE link.outcome='succeeded') AS succeeded,
		COUNT(*) FILTER (WHERE link.outcome='skipped') AS skipped,
		COUNT(*) FILTER (WHERE link.outcome='superseded') AS superseded
		FROM scan_pipeline_run run LEFT JOIN scan_pipeline_analysis link USING (scan_operation_id,scan_attempt)
		LEFT JOIN operation execution ON execution.id=link.operation_id
		WHERE run.scan_operation_id=? AND run.scan_attempt=?
		GROUP BY run.scan_operation_id,run.scan_attempt`, scanID, attempt).Scan(ctx, &status)
	if err != nil {
		return status, fmt.Errorf("read scan pipeline analysis status: %w", err)
	}
	return status, nil
}

// recordScanPipelineAnalysis freezes each linked attempt's terminal outcome.
// It runs in the step's transaction, so a later manual retry cannot rewrite it.
// A grouping invalidation belongs to the same runs as the step that caused it.
func recordScanPipelineAnalysis(ctx context.Context, tx bun.IDB, workID uuid.UUID, step SourceStepName, invalidatedGrouping bool) error {
	if _, err := tx.NewRaw(`WITH settled AS (
			UPDATE scan_pipeline_analysis link SET outcome=step.state, safe_error=step.safe_error, settled_at=clock_timestamp()
			FROM source_analysis_step step
			WHERE link.work_id=? AND link.step=? AND link.outcome IS NULL
			  AND step.work_id=link.work_id AND step.step=link.step
			  AND step.state IN ('succeeded', 'failed', 'skipped')
			RETURNING link.scan_operation_id, link.scan_attempt, link.work_id
		), affected AS (
			UPDATE scan_pipeline_folder folder SET pending=true FROM settled
			JOIN source_analysis_work work ON work.id=settled.work_id
			WHERE ? AND folder.scan_operation_id=settled.scan_operation_id AND folder.scan_attempt=settled.scan_attempt
			  AND folder.root_id=work.source_root_id AND folder.folder=regexp_replace(work.relative_path,'[^/]+$','')
			RETURNING folder.scan_operation_id,folder.scan_attempt
		)
		UPDATE scan_pipeline_run run SET grouping_pending=true
		WHERE (run.scan_operation_id, run.scan_attempt) IN (SELECT * FROM affected)`,
		workID, string(step), invalidatedGrouping).Exec(ctx); err != nil {
		return fmt.Errorf("record scan pipeline analysis outcome: %w", err)
	}
	return nil
}

func supersedeScanPipelineAnalysis(ctx context.Context, tx bun.IDB, workID uuid.UUID, invalidatedGrouping bool) error {
	if _, err := tx.NewRaw(`WITH settled AS (
			UPDATE scan_pipeline_analysis SET outcome='superseded',settled_at=clock_timestamp() WHERE work_id=? AND outcome IS NULL
			RETURNING scan_operation_id, scan_attempt, work_id
		), affected AS (
			UPDATE scan_pipeline_folder folder SET pending=true FROM settled
			JOIN source_analysis_work work ON work.id=settled.work_id
			WHERE ? AND folder.scan_operation_id=settled.scan_operation_id AND folder.scan_attempt=settled.scan_attempt
			  AND folder.root_id=work.source_root_id AND folder.folder=regexp_replace(work.relative_path,'[^/]+$','')
			RETURNING folder.scan_operation_id,folder.scan_attempt
		)
		UPDATE scan_pipeline_run run SET grouping_pending=true
		WHERE (run.scan_operation_id, run.scan_attempt) IN (SELECT * FROM affected)`,
		workID, invalidatedGrouping).Exec(ctx); err != nil {
		return fmt.Errorf("supersede scan pipeline analysis: %w", err)
	}
	return nil
}
