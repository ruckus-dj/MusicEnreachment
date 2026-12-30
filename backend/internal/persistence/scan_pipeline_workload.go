package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type scanPipelineWorkloadEvidence struct {
	stages map[string]ScanPipelineWorkload
	// An unattributable scope can disappear entirely from the displayed map.
	// Keep it for settlement, independently of historical-only error counts.
	automaticScopeUnknown bool
}

func readScanPipelineWorkload(
	ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int, asOf time.Time, current ScanPipelineCurrentErrors,
) (scanPipelineWorkloadEvidence, error) {
	const query = `WITH RECURSIVE
		snapshot_clock(as_of) AS (VALUES (?::timestamptz)),
		scan AS (SELECT * FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?),
		` + scanPipelineSuccessorLineageSQL + `,
		` + scanPipelineScanMatchingWorkloadSQL + `
		SELECT stage,bucket,count(*) AS count FROM scan_pipeline_scan_matching_buckets
		WHERE bucket IS NOT NULL GROUP BY stage,bucket`
	var rows []struct {
		Stage  string
		Bucket string
		Count  int
	}
	if err := tx.NewRaw(query, asOf, scanID, attempt, SourceScanSnapshotVersion).Scan(ctx, &rows); err != nil {
		return scanPipelineWorkloadEvidence{}, fmt.Errorf("read scan pipeline workload: %w", err)
	}

	displayErrors := map[string]*int{
		"scan": current.Scan, "grouping": current.Grouping, "analysis": current.Analysis,
		"matching": current.Matching, "publication": current.Publication,
	}
	workload := make(map[string]ScanPipelineWorkload, len(displayErrors))
	unknown := make(map[string]bool)
	for stage, count := range displayErrors {
		if count != nil {
			workload[stage] = ScanPipelineWorkload{}
		}
	}
	for _, row := range rows {
		entry := workload[row.Stage]
		switch row.Bucket {
		case "active":
			entry.Active = row.Count
		case "ready":
			entry.Ready = row.Count
		case "waiting_dependency":
			entry.WaitingDependency = row.Count
		case "delayed":
			entry.Delayed = row.Count
		case "blocked":
			entry.Blocked = row.Count
		case "failed":
			entry.Failed = row.Count
		case "unknown":
			unknown[row.Stage] = true
			continue
		default:
			return scanPipelineWorkloadEvidence{}, fmt.Errorf("unknown scan pipeline workload bucket %q", row.Bucket)
		}
		workload[row.Stage] = entry
	}
	analysis, err := readScanPipelineAnalysisWorkload(ctx, tx, scanID, attempt, asOf)
	if err != nil {
		return scanPipelineWorkloadEvidence{}, err
	}
	grouping, err := readScanPipelineGroupingWorkload(ctx, tx, scanID, attempt)
	if err != nil {
		return scanPipelineWorkloadEvidence{}, err
	}
	publication, publicationUnknown, err := readScanPipelinePublicationWorkload(ctx, tx, scanID, attempt, asOf)
	if err != nil {
		return scanPipelineWorkloadEvidence{}, err
	}
	grouped := map[string]ScanPipelineWorkload{"analysis": analysis.ScanPipelineWorkload, "grouping": grouping, "publication": publication}
	for stage, entry := range grouped {
		if entry != (ScanPipelineWorkload{}) || displayErrors[stage] != nil {
			workload[stage] = entry
		}
	}
	unknown["analysis"] = analysis.UnknownScope
	unknown["publication"] = publicationUnknown
	for stage, entry := range workload {
		// For scan and matching, terminal River evidence belongs to unsettled
		// operations and display errors count distinct failed operations. The
		// other stages have their own units: in particular, job, album and
		// artwork errors don't count as failed publication positions.
		count := displayErrors[stage]
		if count != nil && (stage == "scan" || stage == "matching") {
			entry.Failed += *count
		}
		if unknown[stage] || count == nil {
			if entry == (ScanPipelineWorkload{}) {
				delete(workload, stage)
				continue
			}
			entry.Partial = true
		}
		workload[stage] = entry
	}
	return scanPipelineWorkloadEvidence{
		stages:                workload,
		automaticScopeUnknown: analysis.UnknownRetry || publicationUnknown || unknown["matching"],
	}, nil
}

const scanPipelineScanMatchingWorkloadSQL = `
	scan_workload_bucket AS (
		SELECT CASE
			WHEN op.id IS NULL OR op.attempt<>scan.scan_attempt THEN 'unknown'
			WHEN op.state NOT IN ('queued','running') OR scan.scan_finished_at IS NOT NULL THEN NULL
			WHEN delivery.state IN ('discarded','cancelled') THEN 'failed'
			WHEN root.id IS NULL OR op.input_snapshot->>'schema_version' IS DISTINCT FROM ?::text
				OR op.input_snapshot->>'source_root_id' IS DISTINCT FROM root.id::text THEN 'blocked'
			WHEN delivery.state='running' AND delivery.attempt>0 AND op.state='running' THEN 'active'
			WHEN delivery.state IN ('available','scheduled','retryable') THEN
				CASE WHEN delivery.scheduled_at>snapshot_clock.as_of THEN 'delayed' ELSE 'ready' END
			WHEN delivery.state='running' THEN 'ready'
			ELSE 'blocked' END AS bucket
		` + scanPipelineScanWorkloadJoins + `
	),` + scanPipelineMatchingWorkloadOperations + `,
	matching_workload_run_buckets AS (
		SELECT CASE
			WHEN route.executing THEN 'active'
			WHEN op.run_state='waiting_policy' THEN 'blocked'
			WHEN op.run_state='waiting_provider' AND EXISTS (
				SELECT 1 FROM matching_provider_dependency dependency
				JOIN matching_workload_operations provider ON provider.id=dependency.request_id
				WHERE dependency.parent_run_id=op.run_id AND dependency.terminal_outcome IS NULL
			) THEN 'waiting_dependency'
			WHEN route.due THEN 'ready'
			WHEN route.scheduled THEN 'delayed'
			WHEN route.failed THEN 'failed'
			ELSE 'blocked' END AS bucket
		FROM matching_workload_operations op CROSS JOIN snapshot_clock
		CROSS JOIN LATERAL (
			SELECT bool_or(job.state='running' AND op.state='running' AND op.run_state='running'
					AND job.id=op.river_job_id AND job.id=op.current_river_job_id
					AND job.id=op.active_river_job_id AND job.attempt=op.active_river_attempt AND job.attempt>0
					AND op.active_execution_epoch=op.execution_epoch AND op.execution_epoch>0) AS executing,
				bool_or((job.state='running' AND op.active_river_job_id IS NULL)
					OR (job.state IN ('available','scheduled','retryable') AND job.scheduled_at<=snapshot_clock.as_of)) AS due,
				bool_or(job.state IN ('available','scheduled','retryable')
					AND job.scheduled_at>snapshot_clock.as_of) AS scheduled,
				bool_or(job.id=op.river_job_id AND job.id=op.current_river_job_id
					AND job.state IN ('discarded','cancelled')) AS failed
			` + scanPipelineMatchingRegisteredDeliveries + `
		) route
		WHERE op.kind='matching_evaluation_v1'
	),
	matching_workload_delivery_buckets AS (
		SELECT CASE
			WHEN ` + currentApplyWaitingLocal + ` THEN 'waiting_dependency'
			WHEN delivery.state='running' AND delivery.attempt>0 AND op.provider_execution_epoch>0
				AND op.provider_delivery_claimed_at>=delivery.attempted_at THEN 'active'
			WHEN delivery.state IN ('discarded','cancelled') THEN 'failed'
			WHEN delivery.state IN ('available','scheduled','retryable') THEN
				CASE WHEN delivery.scheduled_at>snapshot_clock.as_of THEN 'delayed' ELSE 'ready' END
			WHEN delivery.state='running' THEN 'ready'
			ELSE 'blocked' END AS bucket
		FROM matching_workload_operations op CROSS JOIN snapshot_clock
		LEFT JOIN river_job delivery ON ` + operationDiagnosticDeliveryMatch + `
		WHERE ` + scanPipelineMatchingDirectKinds + `
	),
	matching_workload_request_buckets AS (
		SELECT CASE
			WHEN groups.manual OR COALESCE(authority.mode,'automatic')<>'automatic' THEN 'blocked'
			WHEN grouping.needs_refresh THEN 'waiting_dependency'
			WHEN readiness.has_unready THEN CASE WHEN readiness.has_pending_analysis THEN 'waiting_dependency' ELSE 'blocked' END
			ELSE 'ready' END AS bucket
		FROM dispositions request
		JOIN incoming_matching_generation generation ON generation.group_id=request.group_id
			AND generation.requested_generation>=request.generation AND generation.reconciled_generation<request.generation
		LEFT JOIN incoming_group groups ON groups.id=request.group_id
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=request.group_id
		LEFT JOIN incoming_grouping_state grouping ON grouping.singleton
		CROSS JOIN LATERAL (
			SELECT EXISTS (SELECT 1 FROM incoming_group_member member WHERE member.group_id=request.group_id AND NOT member.ready) AS has_unready,
				EXISTS (SELECT 1 FROM incoming_group_member_location member
					JOIN source_analysis_work analysis ON analysis.source_root_id=member.source_root_id
						AND regexp_replace(analysis.relative_path,'[^/]+$','')=regexp_replace(member.relative_path,'[^/]+$','')
					JOIN source_analysis_step step ON step.work_id=analysis.id
					WHERE member.group_id=request.group_id AND analysis.current_location_id IS NOT NULL
						AND step.state IN ('pending','queued','running')) AS has_pending_analysis
		) readiness
		WHERE request.acknowledged_at IS NULL AND NOT EXISTS (
			SELECT 1 FROM scan_pipeline_match_admission admission
			JOIN matching_workload_operations operation ON operation.id=admission.run_id
			WHERE admission.group_id=request.group_id AND admission.generation>=request.generation
		)
	),
	matching_workload_recheck_buckets AS (
		SELECT CASE
			WHEN r.state='publishing' THEN CASE WHEN EXISTS (
				SELECT 1 FROM matching_local_recheck_publication member JOIN work ON work.id=member.operation_id
				JOIN operation op ON op.id=member.operation_id
				WHERE member.recheck_id=r.id AND member.committed_at IS NULL AND op.state IN ('queued','running')
			) THEN 'waiting_dependency' ELSE 'blocked' END
			WHEN route.state='running' AND r.next_recheck_at<=snapshot_clock.as_of THEN 'active'
			WHEN route.state IN ('available','scheduled','retryable') THEN
				CASE WHEN GREATEST(r.next_recheck_at,route.scheduled_at)>snapshot_clock.as_of
					THEN 'delayed' ELSE 'ready' END
			ELSE 'blocked' END AS bucket
		FROM matching_runs JOIN matching_local_recheck r ON r.local_apply_operation_id=matching_runs.run_id
		CROSS JOIN snapshot_clock
		LEFT JOIN LATERAL (` + scanPipelineMatchingRecheckDelivery + `) route ON r.state='waiting'
		-- A terminal member has already taken this recheck out of
		-- the automatic pipeline and into manual review.
		WHERE NOT EXISTS (
			SELECT 1 FROM matching_local_recheck_publication member JOIN work ON work.id=member.operation_id
			JOIN operation op ON op.id=member.operation_id
			LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=op.id
			WHERE member.recheck_id=r.id AND member.committed_at IS NULL
				AND (op.state='failed' OR ending.operation_id IS NOT NULL)
		)
	),
	scan_pipeline_scan_matching_buckets(stage,bucket) AS (
		SELECT 'scan',bucket FROM scan_workload_bucket
		UNION ALL SELECT 'matching',bucket FROM matching_workload_run_buckets
		UNION ALL SELECT 'matching',bucket FROM matching_workload_delivery_buckets
		UNION ALL SELECT 'matching',bucket FROM matching_workload_request_buckets
		UNION ALL SELECT 'matching',bucket FROM matching_workload_recheck_buckets
		UNION ALL SELECT 'matching','unknown' FROM matching_runs run
			WHERE NOT EXISTS (SELECT 1 FROM lineage_operations op WHERE op.id=run.run_id)
	)`

const scanPipelineScanWorkloadJoins = `
	FROM scan CROSS JOIN snapshot_clock
	LEFT JOIN operation op ON op.id=scan.scan_operation_id AND op.kind='scan_source'
	LEFT JOIN source_root root ON root.id=op.target_source_root_id
	LEFT JOIN river_job delivery ON ` + operationDiagnosticDeliveryMatch

const scanPipelineMatchingWorkloadOperations = `
	matching_workload_operations AS (
		SELECT op.*,run.id AS run_id,run.state AS run_state,run.current_river_job_id,
			run.execution_epoch,run.active_execution_epoch,run.active_river_attempt,run.active_river_job_id
		FROM work JOIN operation op USING(id)
		LEFT JOIN matching_run run ON run.operation_id=op.id
		LEFT JOIN scan_pipeline_operation_end ending ON ending.operation_id=op.id
		WHERE op.state IN ('queued','running') AND op.kind<>'publish_track_v1'
			AND ending.operation_id IS NULL AND run.quiesced_at IS NULL
			AND NOT EXISTS (
				SELECT 1 FROM matching_run_target old_target
				JOIN incoming_matching_generation generation ON generation.group_id=old_target.group_id
				JOIN matching_run_target new_target ON new_target.run_id=generation.current_run_id
					AND new_target.group_id=old_target.group_id
				JOIN matching_run replacement ON replacement.id=new_target.run_id
				JOIN lineage_operations newer ON newer.id=replacement.operation_id
				WHERE old_target.run_id=run.id AND run.fence_version=2
					AND new_target.target_generation>old_target.target_generation
					AND replacement.quiesced_at IS NULL AND newer.stage<>'stale'
			)
	)`

const scanPipelineMatchingRegisteredDeliveries = `
	FROM matching_delivery registration
	JOIN river_job job ON job.id=registration.river_job_id
		AND job.queue='` + MatchingLocalQueue + `'
		AND job.kind IN ('matching_evaluation_v1','matching_artist_calculation_v1','matching_fallback_calculation_v1')
		AND job.args=jsonb_build_object('operation_id',op.id::text)
	WHERE registration.run_id=op.run_id AND registration.operation_attempt=op.attempt AND registration.consumed_at IS NULL
		AND (job.id=op.current_river_job_id OR NOT EXISTS (
			SELECT 1 FROM matching_acquisition acquisition WHERE acquisition.run_id=op.run_id
				AND acquisition.current_phase IN ('artist_current_calculation','fallback_current_wait','fallback_current_calculation')
		))`

const scanPipelineMatchingDirectKinds = `(op.kind='matching_apply_v1' OR left(op.kind,9)='provider_')`

const scanPipelineMatchingRecheckDelivery = `
	SELECT j.* FROM river_job j
	WHERE (j.state IN ('available','retryable','scheduled')
			OR (j.state='running' AND j.attempt>0 AND r.next_recheck_at<=snapshot_clock.as_of))
	AND (
		(j.kind IN ('` + MatchingLocalRecheckDueJobKind + `','` + MatchingLocalRecheckSettlementJobKind + `')
			AND j.queue='` + MatchingLocalRecheckQueue + `')
		OR (j.kind='` + MatchingLocalRecheckFetchJobKind + `' AND j.queue='` + MusicBrainzFetchQueue + `'))
	AND j.args->>'recheck_id'=r.id::text
	AND CASE WHEN pg_input_is_valid(COALESCE(j.args->>'due_at',j.args->>'due'),'timestamptz')
		THEN ` + matchingLocalRecheckExactClaimSQL + ` ELSE false END
	AND ` + matchingLocalRecheckOwnsDeliverySQL + `
	ORDER BY (j.state='running') DESC,j.scheduled_at,j.id LIMIT 1`
