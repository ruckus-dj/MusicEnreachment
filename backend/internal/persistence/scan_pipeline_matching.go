package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type scanPipelineGroupingTarget struct {
	ScanOperationID uuid.UUID `json:"scan_operation_id"`
	ScanAttempt     int       `json:"scan_attempt"`
	GroupID         uuid.UUID `json:"group_id"`
}

const scanPipelineScopedGroupsSQL = `SELECT DISTINCT scan.scan_operation_id,scan.scan_attempt,member.group_id
	FROM scan_pipeline_run scan JOIN scan_pipeline_folder folder USING(scan_operation_id,scan_attempt)
	JOIN incoming_group_member_location member ON member.source_root_id=folder.root_id
	  AND regexp_replace(member.relative_path,'[^/]+$','')=folder.folder
	WHERE scan.grouping_pending AND folder.pending`

func readScanPipelineGroupingTargets(ctx context.Context, tx bun.IDB) ([]scanPipelineGroupingTarget, error) {
	targets := make([]scanPipelineGroupingTarget, 0)
	if err := tx.NewRaw(scanPipelineScopedGroupsSQL).Scan(ctx, &targets); err != nil {
		return nil, fmt.Errorf("capture previous scan pipeline grouping targets: %w", err)
	}
	return targets, nil
}

// Grouping is physically global today. Attribute only groups in a changed
// folder, including surviving groups that lost their last member in it.
func recordScanPipelineGroupingTargets(ctx context.Context, tx bun.IDB, previous []scanPipelineGroupingTarget) error {
	old, err := json.Marshal(previous)
	if err != nil {
		return fmt.Errorf("encode previous scan pipeline grouping targets: %w", err)
	}
	if _, err := tx.NewRaw(`WITH scoped AS (`+scanPipelineScopedGroupsSQL+`
		UNION SELECT * FROM jsonb_to_recordset(?::jsonb)
			AS previous(scan_operation_id uuid,scan_attempt integer,group_id uuid)
	) INSERT INTO scan_pipeline_match_request
		SELECT scoped.scan_operation_id,scoped.scan_attempt,scoped.group_id,
			COALESCE(generation.requested_generation,0),
			COALESCE(groups.manual,false) OR COALESCE(authority.mode,'automatic') <> 'automatic'
		FROM scoped LEFT JOIN incoming_group groups ON groups.id=scoped.group_id
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=groups.id
		LEFT JOIN incoming_matching_generation generation ON generation.group_id=scoped.group_id
		WHERE generation.requested_generation > generation.reconciled_generation
			OR groups.manual OR COALESCE(authority.mode,'automatic') <> 'automatic'
		ON CONFLICT DO NOTHING`, string(old)).Exec(ctx); err != nil {
		return fmt.Errorf("attribute scoped matching requests to scan pipeline: %w", err)
	}
	return nil
}

// Shared analysis evidence can invalidate an existing group in another folder
// before a refresh has a chance to associate the new location with that group.
func recordScanPipelineSharedAnalysisRequests(ctx context.Context, tx bun.IDB, locationIDs, groupIDs []uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_match_request
		SELECT DISTINCT link.scan_operation_id,link.scan_attempt,generation.group_id,generation.requested_generation,false
		FROM source_analysis_work work
		JOIN scan_pipeline_analysis link ON link.work_id=work.id AND link.outcome IS NULL
		JOIN scan_pipeline_run run USING(scan_operation_id,scan_attempt)
		CROSS JOIN incoming_matching_generation generation
		WHERE work.current_location_id IN (?) AND generation.group_id IN (?) AND run.result IS NULL
		ON CONFLICT DO NOTHING`, bun.List(locationIDs), bun.List(groupIDs)).Exec(ctx); err != nil {
		return fmt.Errorf("attribute shared analysis matching requests to scan pipeline: %w", err)
	}
	return nil
}

func recordScanPipelineMatchingAdmission(ctx context.Context, tx bun.IDB, groupID uuid.UUID, generation int64, runID uuid.UUID) error {
	if generation < 1 {
		return nil
	}
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id)
		VALUES(?,?,?) ON CONFLICT(group_id,generation) DO UPDATE SET run_id=EXCLUDED.run_id
		WHERE scan_pipeline_match_admission.acknowledged_at IS NULL`, groupID, generation, runID).Exec(ctx); err != nil {
		return fmt.Errorf("record scan pipeline matching admission: %w", err)
	}
	return nil
}

func acknowledgeScanPipelineMatching(ctx context.Context, tx bun.IDB, groupID uuid.UUID, generation int64) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_match_admission(group_id,generation,acknowledged_at)
		VALUES(?,?,clock_timestamp()) ON CONFLICT(group_id,generation) DO UPDATE
		SET acknowledged_at=EXCLUDED.acknowledged_at WHERE scan_pipeline_match_admission.acknowledged_at IS NULL`,
		groupID, generation).Exec(ctx); err != nil {
		return fmt.Errorf("record scan pipeline matching acknowledgement: %w", err)
	}
	return nil
}

func recordScanPipelineMatchingFollowup(ctx context.Context, tx bun.IDB, runID, groupID uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_match_followup
		SELECT ?,group_id,requested_generation FROM incoming_matching_generation WHERE group_id=?
		  AND NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end WHERE operation_id=?)
		ON CONFLICT DO NOTHING`, runID, groupID, runID).Exec(ctx); err != nil {
		return fmt.Errorf("record scan pipeline matching continuation: %w", err)
	}
	return nil
}

func recordScanPipelineMatchingReplacement(ctx context.Context, tx bun.IDB, runID, replacementRunID, groupID uuid.UUID, admittedGeneration int64) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_match_followup
		SELECT ?,group_id,reconciliation_generation FROM matching_run_target
		WHERE run_id=? AND group_id=? AND reconciliation_generation>?
		ON CONFLICT DO NOTHING`, runID, replacementRunID, groupID, admittedGeneration).Exec(ctx); err != nil {
		return fmt.Errorf("attribute replacement of obsolete matching run: %w", err)
	}
	return nil
}

func recordScanPipelineMatchingReview(ctx context.Context, tx bun.IDB, runID, groupID uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_match_review
		SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end WHERE operation_id=?)
		ON CONFLICT DO NOTHING`, runID, groupID, runID).Exec(ctx); err != nil {
		return fmt.Errorf("attribute matching review to scan pipeline: %w", err)
	}
	return nil
}

const recordDeletedPipelineRechecksSQL = ` RETURNING local_apply_operation_id
	), recorded AS (
		INSERT INTO scan_pipeline_recheck_completion
		SELECT DISTINCT local_apply_operation_id, statement_timestamp() FROM removed
		ON CONFLICT(parent_run_id) DO UPDATE SET settled_at=EXCLUDED.settled_at
	) SELECT count(*) FROM removed`

// deleteTrackedMatchingLocalRechecks records the end of a retained automatic
// retry in its deletion transaction. query is a static DELETE from the caller.
func deleteTrackedMatchingLocalRechecks(ctx context.Context, tx bun.IDB, query string, args ...any) (int64, error) {
	var count int64
	err := tx.NewRaw(`WITH removed AS (`+query+recordDeletedPipelineRechecksSQL, args...).Scan(ctx, &count)
	return count, err
}

// ObserveScanPipelineMatchingBlock records that reconciliation reached a manual
// or terminally unready group. It deliberately does not change the scheduler's
// requested/reconciled generations, so a later explicit decision still works.
func (repository *SourceInventoryRepository) ObserveScanPipelineMatchingBlock(ctx context.Context, groupID uuid.UUID, generation int64) error {
	if _, err := repository.db.NewRaw(`INSERT INTO scan_pipeline_match_admission(group_id,generation,acknowledged_at,manual)
		SELECT groups.id, req.requested_generation, clock_timestamp(), true
		FROM incoming_group groups JOIN incoming_matching_generation req ON req.group_id=groups.id
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=groups.id
		WHERE groups.id=? AND req.requested_generation=? AND req.reconciled_generation<?
		  AND NOT (SELECT needs_refresh FROM incoming_grouping_state WHERE singleton)
		  AND (groups.manual OR COALESCE(authority.mode,'automatic') <> 'automatic' OR (
			EXISTS (SELECT 1 FROM incoming_group_member WHERE group_id=groups.id AND NOT ready)
			AND NOT EXISTS (
				SELECT 1 FROM incoming_group_member_location member
				JOIN source_analysis_work work ON work.source_root_id=member.source_root_id
				  AND regexp_replace(work.relative_path,'[^/]+$','')=regexp_replace(member.relative_path,'[^/]+$','')
				JOIN source_analysis_step step ON step.work_id=work.id
				WHERE member.group_id=groups.id AND work.current_location_id IS NOT NULL
				  AND step.state IN ('pending','queued','running')
			)
		  ))
		ON CONFLICT(group_id,generation) DO UPDATE SET acknowledged_at=EXCLUDED.acknowledged_at,manual=true
		WHERE scan_pipeline_match_admission.acknowledged_at IS NULL`, groupID, generation, generation).Exec(ctx); err != nil {
		return fmt.Errorf("observe manual block for scan pipeline: %w", err)
	}
	return nil
}

// recordScanPipelineMatchingManualDisposition marks an already acknowledged
// generation as manual review. It must run in the caller's acknowledgement
// transaction so the disposition and the generation settle together.
func recordScanPipelineMatchingManualDisposition(ctx context.Context, tx bun.IDB, groupID uuid.UUID, generation int64) error {
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_match_admission SET manual=true
		WHERE group_id=? AND generation=? AND run_id IS NULL`, groupID, generation).Exec(ctx); err != nil {
		return fmt.Errorf("record manual fallback disposition: %w", err)
	}
	return nil
}
