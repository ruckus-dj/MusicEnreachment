package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

type publicationReconciliationJobRetryer interface {
	JobRetryTx(context.Context, *sql.Tx, int64) (*rivertype.JobRow, error)
}

// RetryPublicationReconciliationOperation reopens the exact failed event and
// its original River job, provided no newer reconciliation has superseded it.
func (repository *SetupManagerRepository) RetryPublicationReconciliationOperation(ctx context.Context, id uuid.UUID, client RiverInserter) (*Operation, error) {
	retryer, ok := client.(publicationReconciliationJobRetryer)
	if !ok || id == uuid.Nil {
		return nil, fmt.Errorf("retry publication reconciliation: transactional River retry and operation are required")
	}
	var result *Operation
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var hint publicationReconciliationEvent
		if err := tx.NewRaw(`SELECT output_epoch,position_id FROM publication_reconciliation_event WHERE operation_id=?`, id).Scan(ctx, &hint); err != nil {
			return fmt.Errorf("retry publication reconciliation: read event: %w", err)
		}
		current, err := lockPublicationReconciliationRequest(ctx, tx, hint.OutputEpoch, hint.PositionID)
		if err != nil {
			return err
		}
		if !current {
			return fmt.Errorf("retry publication reconciliation: request or output epoch changed")
		}
		var events []publicationReconciliationEvent
		if err := tx.NewRaw(`SELECT * FROM publication_reconciliation_event WHERE output_epoch=? AND position_id=? ORDER BY created_at,id FOR UPDATE`, hint.OutputEpoch, hint.PositionID).Scan(ctx, &events); err != nil {
			return fmt.Errorf("retry publication reconciliation: lock events: %w", err)
		}
		var event *publicationReconciliationEvent
		for i := range events {
			if events[i].OperationID == id {
				event = &events[i]
			} else if events[i].State == "pending" || events[i].State == "dispatched" {
				return fmt.Errorf("retry publication reconciliation: newer or active event exists")
			}
		}
		if event == nil || event.State != "completed" || event.RegisteredJobID == nil || event.Claimed {
			return fmt.Errorf("retry publication reconciliation: event is not settled")
		}
		var generation int64
		if err := tx.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`, hint.OutputEpoch, hint.PositionID).Scan(ctx, &generation); err != nil {
			return err
		}
		if generation != event.ObservedGeneration {
			return fmt.Errorf("retry publication reconciliation: generation was superseded")
		}
		job, err := lockPublicationReconciliationJob(ctx, tx, *event.RegisteredJobID)
		if err != nil {
			return err
		}
		if job == nil || (job.State != "cancelled" && job.State != "discarded" && job.State != "completed") || job.Kind != PublicationReconciliationOperationKind {
			return fmt.Errorf("retry publication reconciliation: terminal job is missing or invalid")
		}
		var args PublicationReconciliationJobArgs
		decoder := json.NewDecoder(bytes.NewReader(job.Args))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&args); err != nil || args.OperationID != id {
			return fmt.Errorf("retry publication reconciliation: job identity mismatch")
		}
		op, err := repository.GetOperationForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if op.Kind != PublicationReconciliationOperationKind || op.State != "failed" || op.Stage != "failed" ||
			op.SafeError == nil || *op.SafeError != "publication reconciliation delivery failed; manual intervention required" ||
			op.RiverJobID == nil || *op.RiverJobID != *event.RegisteredJobID {
			return fmt.Errorf("retry publication reconciliation: operation is not a terminal delivery failure")
		}
		if err := rejectPublicationReconciliationToolHold(ctx, tx, id); err != nil {
			return err
		}
		retried, err := retryer.JobRetryTx(ctx, tx.Tx, *event.RegisteredJobID)
		if err != nil {
			return fmt.Errorf("retry publication reconciliation: retry River job: %w", err)
		}
		if retried == nil || retried.ID != *event.RegisteredJobID || retried.State != rivertype.JobStateAvailable {
			return fmt.Errorf("retry publication reconciliation: River job did not become available")
		}
		if _, err := tx.NewRaw(`UPDATE publication_reconciliation_event SET state='dispatched',completed_at=NULL,delivery_epoch=delivery_epoch+1,highest_delivery_attempt=0,delivery_claimed=false,claim_token=NULL WHERE id=?`, event.ID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`UPDATE operation SET state='queued',stage='queued',safe_error=NULL,started_at=NULL,finished_at=NULL,updated_at=now(),attempt=attempt+1 WHERE id=?`, id).Exec(ctx); err != nil {
			return err
		}
		result, err = repository.GetOperationForUpdate(ctx, tx, id)
		return err
	})
	return result, err
}
