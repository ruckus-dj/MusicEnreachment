package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

// ScanPipelineRetrySummary pairs a stage's attributable retry count with its
// nearest exact delivery. A nil count means no positions can be proven; a
// partial count is only a lower bound.
type ScanPipelineRetrySummary struct {
	Positions          *int
	Partial            bool
	ScheduledAt        time.Time
	JobID              int64
	Kind               string
	OperationID        uuid.UUID
	RiverAttempt       *int
	Reason             string
	HTTPStatus         *int
	DeliveryDiagnostic *DeliveryDiagnostic
}

// Each stage query returns at most one fact: its nearest confirmed delivery
// and the total number of distinct positions proved by any of its retries.
type scanPipelineRetryFact struct {
	Stage       string
	Positions   *int
	Partial     bool
	ScheduledAt time.Time
	JobID       int64
	Kind        string
	OperationID uuid.UUID
}

// Unlike workload's delayed bucket, a future initial delivery is not a retry.
// Compare the River timestamp itself, not a workflow timer or a derived due date.
const scanPipelineFutureRetrySQL = `(job.attempted_at IS NOT NULL AND job.scheduled_at>clock.as_of AND ` +
	currentDeliveryRetryBeforeClock + "clock.as_of" + currentDeliveryRetryAfterClock + `)`

func readScanPipelineRetries(
	ctx context.Context, db bun.IDB, scanID uuid.UUID, attempt int, asOf time.Time,
) (map[string]ScanPipelineRetrySummary, error) {
	const query = `WITH RECURSIVE
		snapshot_clock(as_of) AS (VALUES (?::timestamptz)),
		scan AS (SELECT * FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?),
		` + scanPipelineSuccessorLineageSQL + `,
		` + scanPipelineMatchingWorkloadOperations + `,
		core(stage, scheduled_at, job_id, kind, operation_id) AS (
			SELECT 'scan',job.scheduled_at,job.id,job.kind,op.id
			` + scanPipelineScanWorkloadJoins + `
			CROSS JOIN snapshot_clock clock
			CROSS JOIN LATERAL (SELECT delivery.*) job
			WHERE op.attempt=scan.scan_attempt AND op.state IN ('queued','running')
				AND scan.scan_finished_at IS NULL AND root.id IS NOT NULL
				AND op.input_snapshot->>'schema_version'=?::text
				AND op.input_snapshot->>'source_root_id'=root.id::text
				AND ` + scanPipelineFutureRetrySQL + `
			UNION ALL
			SELECT DISTINCT 'analysis',job.scheduled_at,job.id,job.kind,op.id
			` + scanPipelineAnalysisWorkloadJoins + `
			JOIN scan ON scan.scan_operation_id=link.scan_operation_id AND scan.scan_attempt=link.scan_attempt
			CROSS JOIN snapshot_clock clock
			CROSS JOIN LATERAL (SELECT delivery.*) job
			WHERE eligibility.current_inventory AND step.state IN ('queued','running')
				AND op.state IN ('queued','running') AND ` + scanPipelineFutureRetrySQL + `
			UNION ALL
			SELECT 'matching',job.scheduled_at,job.id,job.kind,op.id
			FROM matching_workload_operations op CROSS JOIN snapshot_clock clock
			CROSS JOIN LATERAL (
				SELECT job.* ` + scanPipelineMatchingRegisteredDeliveries + `
			) job
			WHERE op.kind='matching_evaluation_v1' AND op.run_state<>'waiting_policy'
				AND ` + scanPipelineFutureRetrySQL + `
			UNION ALL
			SELECT 'matching',job.scheduled_at,job.id,job.kind,op.id
			FROM matching_workload_operations op CROSS JOIN snapshot_clock clock
			JOIN river_job delivery ON ` + operationDiagnosticDeliveryMatch + `
			CROSS JOIN LATERAL (SELECT delivery.*) job
			WHERE ` + scanPipelineMatchingDirectKinds + ` AND ` + scanPipelineFutureRetrySQL + `
				AND (op.kind='matching_apply_v1' OR EXISTS (
					SELECT 1 FROM matching_provider_dependency dependency
					JOIN matching_workload_operations parent ON parent.run_id=dependency.parent_run_id
					WHERE dependency.request_id=op.id AND dependency.terminal_outcome IS NULL
				))
			UNION ALL
			SELECT 'matching',job.scheduled_at,job.id,job.kind,NULL::uuid
			FROM matching_runs JOIN matching_local_recheck r ON r.local_apply_operation_id=matching_runs.run_id
			CROSS JOIN snapshot_clock
			CROSS JOIN snapshot_clock clock
			CROSS JOIN LATERAL (` + scanPipelineMatchingRecheckDelivery + `) job
			WHERE r.state='waiting' AND ` + scanPipelineFutureRetrySQL + `
		)
		-- An operation, linked analysis step, or matching group is not a track position.
		SELECT DISTINCT ON (stage) stage,scheduled_at,job_id,kind,operation_id
		FROM core ORDER BY stage,scheduled_at,job_id`
	var facts []scanPipelineRetryFact
	if err := db.NewRaw(query, asOf, scanID, attempt, SourceScanSnapshotVersion).Scan(ctx, &facts); err != nil {
		return nil, fmt.Errorf("read scan pipeline core retries: %w", err)
	}
	publication, err := readScanPipelinePublicationRetries(ctx, db, scanID, attempt, asOf)
	if err != nil {
		return nil, err
	}
	// Grouping's shared coordinator has no per-attempt delivery claim. Its
	// workload remains visible, but a queue retry cannot describe this scan.
	facts = append(facts, publication...)
	if len(facts) == 0 {
		return nil, nil
	}
	summaries := make(map[string]ScanPipelineRetrySummary, len(facts))
	for _, fact := range facts {
		summary := ScanPipelineRetrySummary{
			Positions: fact.Positions, Partial: fact.Partial || fact.Positions == nil,
			ScheduledAt: fact.ScheduledAt, JobID: fact.JobID, Kind: fact.Kind, OperationID: fact.OperationID,
		}
		if err := readScanPipelineRetryDiagnostic(ctx, db, &summary); err != nil {
			return nil, err
		}
		summaries[fact.Stage] = summary
	}
	return summaries, nil
}

func readScanPipelineRetryDiagnostic(ctx context.Context, db bun.IDB, summary *ScanPipelineRetrySummary) error {
	var row struct {
		Evidence     *deliveryDiagnosticEvidence `bun:"evidence,type:jsonb"`
		RiverAttempt *int
	}
	err := db.NewRaw(`SELECT CASE WHEN diagnostic.operation_id IS NOT NULL
			THEN `+currentOperationPersistedEvidence+`
			ELSE `+currentRiverDiagnosticEvidenceSQL("job.id")+` END AS evidence,
			`+currentRiverAttemptSQL("job")+` AS river_attempt
		FROM river_job job
		CROSS JOIN LATERAL (SELECT job.*) delivery
		LEFT JOIN operation op ON op.id=? AND (`+operationDiagnosticDeliveryMatch+`)
		LEFT JOIN operation_delivery_diagnostic diagnostic ON `+currentOperationDiagnosticIdentity+`
			AND diagnostic.river_attempted_at=job.attempted_at
			AND (diagnostic.river_attempt=job.attempt OR (job.state IN ('available','scheduled')
				AND jsonb_exists(job.metadata,'snoozes') AND diagnostic.river_attempt=job.attempt+1))
		WHERE job.id=?`, summary.OperationID, summary.JobID).Scan(ctx, &row)
	if err != nil {
		return fmt.Errorf("read scan pipeline retry diagnostic: %w", err)
	}
	summary.Reason = deliverydiagnostic.ReasonUnknown
	summary.RiverAttempt = row.RiverAttempt
	if detail, output := row.Evidence.decode(); detail != nil {
		summary.Reason = output.Reason
		summary.HTTPStatus = deliveryHTTPStatusPointer(output.HTTPStatus)
		summary.DeliveryDiagnostic = detail
		summary.RiverAttempt = &output.Attempt
	}
	return nil
}
