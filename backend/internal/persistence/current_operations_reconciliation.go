package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PublicationReconciliationDependency is a read-only explanation of which
// operation currently owns work related to a parked reconciliation.
type PublicationReconciliationDependency struct {
	Kind             string     `bun:"kind"`
	OperationID      uuid.UUID  `bun:"operation_id"`
	State            string     `bun:"state"`
	DisplayState     string     `bun:"display_state"`
	Stage            string     `bun:"stage"`
	SafeError        *string    `bun:"safe_error"`
	RetryScheduledAt *time.Time `bun:"retry_scheduled_at"`
}

func loadCurrentOperationReconciliationDependencies(ctx context.Context, tx bun.Tx, rows []currentOperationTargetRow) error {
	var waiting []uuid.UUID
	for _, row := range rows {
		if row.Kind == PublicationReconciliationOperationKind && row.State == "failed" && row.Stage == "waiting" &&
			row.SafeError != nil && *row.SafeError == PublicationReconciliationBusyAttemptReason {
			waiting = append(waiting, row.ID)
		}
	}
	if len(waiting) == 0 {
		return nil
	}

	var dependencies []struct {
		PublicationReconciliationDependency `bun:",extend"`
		WaitingOperationID                  uuid.UUID `bun:"waiting_operation_id"`
	}
	// Scope both relationships by the event's position and output epoch. The
	// retained attempt takes precedence; only otherwise follow a newer generation.
	err := tx.NewRaw(`SELECT DISTINCT ON (original.operation_id)
			original.operation_id AS waiting_operation_id, op.id AS operation_id,
			CASE WHEN blocker.operation_id IS NOT NULL THEN 'blocking_publication' ELSE 'successor' END AS kind,
			op.state, op.stage, op.safe_error, execution.display_state, execution.retry_scheduled_at
		FROM publication_reconciliation_event original
		JOIN publication_namespace_state namespace ON namespace.singleton AND namespace.output_epoch=original.output_epoch
		LEFT JOIN track_publication_attempt blocker ON blocker.position_id=original.position_id AND blocker.epoch=original.output_epoch
		LEFT JOIN publication_reconciliation_event newer ON blocker.operation_id IS NULL
			AND newer.position_id=original.position_id AND newer.output_epoch=original.output_epoch
			AND newer.observed_generation>original.observed_generation AND newer.state<>'cancelled'
		JOIN operation op ON op.id=COALESCE(blocker.operation_id,newer.operation_id)`+currentOperationExecution+`
		WHERE original.operation_id IN (?)
		ORDER BY original.operation_id,newer.observed_generation DESC,newer.created_at DESC,newer.id DESC`,
		bun.List(waiting)).Scan(ctx, &dependencies)
	if err != nil {
		return fmt.Errorf("list current publication reconciliation dependencies: %w", err)
	}
	byWaitingID := make(map[uuid.UUID]*PublicationReconciliationDependency, len(dependencies))
	for i := range dependencies {
		dependency := &dependencies[i]
		byWaitingID[dependency.WaitingOperationID] = &dependency.PublicationReconciliationDependency
	}
	for i := range rows {
		rows[i].ReconciliationDependency = byWaitingID[rows[i].ID]
	}
	return nil
}
