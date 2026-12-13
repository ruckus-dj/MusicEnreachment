package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

const pipelineDetachedDeliveryLimit = 50

// PipelineDetachedDelivery is a bounded read of River-owned diagnostic facts.
// It contains no job arguments, errors, or arbitrary output metadata.
type PipelineDetachedDelivery struct {
	JobID              int64               `bun:"job_id"`
	Queue              string              `bun:"queue"`
	Kind               string              `bun:"kind"`
	Attempt            int                 `bun:"attempt"`
	RiverAttempt       *int                `bun:"river_attempt"`
	DeliveryReason     string              `bun:"delivery_reason"`
	DeliveryHTTPStatus *int                `bun:"-"`
	DeliveryDiagnostic *DeliveryDiagnostic `bun:"-"`
	RetryScheduledAt   *time.Time          `bun:"retry_scheduled_at"`
	FinishedAt         *time.Time          `bun:"finished_at"`
}

// An operation ID in the arguments may be a parent, not the owner of the
// delivery shown in the current operations read model.
var pipelineDeliveryNotRepresented = `NOT EXISTS (
	SELECT 1 FROM operation op
	CROSS JOIN LATERAL (SELECT job.*) AS delivery` + currentMatchingDeliveryJoin + `
	WHERE op.id=CASE
		WHEN pg_input_is_valid(job.args->>'operation_id','uuid')
		THEN (job.args->>'operation_id')::uuid END
	AND ((` + currentOperationDeliveryMatch + ` AND (
		job.state IN ('discarded','cancelled') OR (
			(job.state='completed' OR op.state IN ('queued','running')) AND (op.kind<>'publish_track_v1' OR EXISTS (
				SELECT 1 FROM track_publication_attempt attempt JOIN publication_namespace_state ns
				ON ns.singleton AND ns.output_epoch=attempt.epoch WHERE attempt.operation_id=op.id
			))
		)
	)) OR (matching_delivery.id=job.id AND matching_delivery.retry_at IS NOT NULL)
		OR (op.state='failed' AND op.river_job_id=job.id AND (` + currentMatchingTerminalDiagnosticMatch + `)
			AND EXISTS (SELECT 1 FROM operation_delivery_diagnostic diagnostic
					WHERE ` + currentOperationDiagnosticIdentity + ` AND diagnostic.terminal_failure)))
)`

func listPipelineDetachedDeliveries(ctx context.Context, db bun.IDB) ([]PipelineDetachedDelivery, error) {
	var rows []struct {
		PipelineDetachedDelivery `bun:",extend"`
		DeliveryEvidence         *deliveryDiagnosticEvidence `bun:"delivery_evidence,type:jsonb"`
	}
	err := db.NewRaw(`WITH scheduled AS (
		SELECT job.id AS job_id, job.queue, job.kind, job.attempt, job.attempted_at, job.metadata,
			job.state, job.scheduled_at AS retry_scheduled_at, NULL::timestamptz AS finished_at
		FROM river_job job
		WHERE job.attempted_at IS NOT NULL AND `+currentDeliveryRetry+` AND `+pipelineDeliveryNotRepresented+`
		ORDER BY job.scheduled_at, job.id LIMIT ?
	), settled AS (
		SELECT job.id AS job_id, job.queue, job.kind, job.attempt, job.attempted_at, job.metadata,
			job.state, NULL::timestamptz AS retry_scheduled_at, job.finalized_at AS finished_at
		FROM river_job job
		WHERE (job.state IN ('discarded','cancelled') OR `+currentDeliveryFailedAcknowledged+`) AND job.finalized_at IS NOT NULL
			AND `+pipelineDeliveryNotRepresented+`
		ORDER BY job.finalized_at DESC, job.id DESC LIMIT ?
	)
	SELECT job.job_id, job.queue, job.kind, GREATEST(job.attempt,1) AS attempt,
		`+currentRiverAttemptSQL("job")+` AS river_attempt,
		CASE WHEN job.state='cancelled' THEN 'cancelled' ELSE 'reason_unknown' END AS delivery_reason,
		CASE WHEN job.state<>'cancelled' OR `+currentDeliveryCancelledByWorker+` THEN
			`+currentRiverDiagnosticEvidenceSQL("job.job_id")+`
		END AS delivery_evidence, job.retry_scheduled_at, job.finished_at
	FROM (SELECT * FROM scheduled UNION ALL SELECT * FROM settled) job
	ORDER BY job.retry_scheduled_at NULLS LAST, job.finished_at DESC NULLS LAST, job.job_id`,
		pipelineDetachedDeliveryLimit, pipelineDetachedDeliveryLimit).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("read detached pipeline deliveries: %w", err)
	}
	result := make([]PipelineDetachedDelivery, 0, len(rows))
	for _, row := range rows {
		projected := row.PipelineDetachedDelivery
		if detail, output := row.DeliveryEvidence.decode(); detail != nil {
			projected.DeliveryDiagnostic = detail
			if output.Reason != deliverydiagnostic.ReasonUnknown {
				projected.DeliveryReason = output.Reason
			}
			projected.DeliveryHTTPStatus = deliveryHTTPStatusPointer(output.HTTPStatus)
			projected.Attempt = output.Attempt
			projected.RiverAttempt = &output.Attempt
		}
		result = append(result, projected)
	}
	return result, nil
}
