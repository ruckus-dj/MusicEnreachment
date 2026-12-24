package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func recordPublicationResultReceiptTx(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, applicationAttempt int) error {
	if _, err := tx.NewRaw(`INSERT INTO publication_result_receipt
		(operation_id,application_attempt,position_id,output_epoch,generation) VALUES (?,?,?,?,?)`,
		attempt.OperationID, applicationAttempt, attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration).Exec(ctx); err != nil {
		return fmt.Errorf("commit publication result: record generation settlement: %w", err)
	}
	return nil
}

// readScanPipelinePublicationResultTx reads only proven generation settlements
// in this scan attempt's automatic lineage. A preserved end denotes a failure
// before an explicit retry, even if recovery reused the same application
// attempt number. Such a later success is not part of this lineage.
func readScanPipelinePublicationResultTx(ctx context.Context, tx bun.Tx, scanID uuid.UUID, attempt int) (*time.Time, error) {
	const query = `WITH RECURSIVE scan AS (
		SELECT * FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?
	),` + scanPipelineSuccessorLineageSQL + `
	SELECT receipt.recorded_at FROM work
	JOIN publication_result_receipt receipt ON receipt.operation_id=work.id
	LEFT JOIN operation op ON op.id=work.id
	WHERE ((op.kind='publish_track_v1' AND op.state='succeeded' AND receipt.application_attempt=op.attempt)
		OR (op.id IS NULL AND EXISTS (SELECT FROM operation_completion_receipt completed
			WHERE completed.operation_id=work.id AND completed.kind='publish_track_v1')))
		AND NOT EXISTS (SELECT 1 FROM scan_pipeline_operation_end ending WHERE ending.operation_id=work.id)
	ORDER BY receipt.recorded_at DESC,receipt.receipt_order DESC LIMIT 1`
	var recordedAt time.Time
	if err := tx.NewRaw(query, scanID, attempt).Scan(ctx, &recordedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read scan pipeline publication result: %w", err)
	}
	return &recordedAt, nil
}
