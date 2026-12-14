package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

func requiresPublicationOperationOwner(kind string) bool {
	switch kind {
	case "publish_track_v1", "cleanup_publication_sources_v1", "retry_publication_sources_v1":
		return true
	default:
		return false
	}
}

// Only cleanup admissions use this writer. They already hold the output gate
// and must validate the items or retry grant before committing.
func (repository *SetupManagerRepository) enqueueOwnedCleanupOperationTx(
	ctx context.Context, tx bun.Tx, op *Operation, client RiverInserter, args river.JobArgs,
) error {
	if (op.Kind != "cleanup_publication_sources_v1" && op.Kind != "retry_publication_sources_v1") || args.Kind() != op.Kind {
		return fmt.Errorf("enqueue publication cleanup: invalid delivery kind")
	}
	inserted, err := client.InsertTx(ctx, tx.Tx, args, nil)
	if err != nil {
		return fmt.Errorf("enqueue publication cleanup: insert River job: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID <= 0 {
		return fmt.Errorf("enqueue publication cleanup: River job is missing")
	}
	op.RiverJobID = &inserted.Job.ID
	return repository.insertOperationWith(ctx, tx, op)
}

// Validate the final state in the transaction that admits, requeues, or
// retires an owner. Terminal and unrelated operations need no live owner.
func validatePublicationOperationOwnership(ctx context.Context, tx bun.IDB, operationID uuid.UUID) error {
	var kind string
	var originalID uuid.UUID
	var matches bool
	err := tx.NewRaw(`SELECT o.kind,
		COALESCE((o.input_snapshot->>'original_operation_id')::uuid,?),
		CASE o.kind
			WHEN 'publish_track_v1' THEN EXISTS (
				SELECT 1 FROM track_publication_attempt a WHERE a.operation_id=o.id
					AND a.position_id=(o.input_snapshot->>'position_id')::uuid
					AND a.epoch=(o.input_snapshot->>'output_epoch')::uuid
					AND a.intent_kind=o.input_snapshot->>'intent_kind')
			WHEN 'cleanup_publication_sources_v1' THEN EXISTS (
				SELECT 1 FROM source_cleanup_item i WHERE i.operation_id=o.id
					AND i.position_id=(o.input_snapshot->>'position_id')::uuid
					AND i.epoch=(o.input_snapshot->>'output_epoch')::uuid)
			ELSE false END
		FROM operation o WHERE o.id=? AND o.state IN ('queued','running')
			AND o.kind IN ('publish_track_v1','cleanup_publication_sources_v1','retry_publication_sources_v1')`,
		uuid.Nil, operationID).Scan(ctx, &kind, &originalID, &matches)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("validate publication operation owner: %w", err)
	}
	if kind == "retry_publication_sources_v1" {
		return requirePublicationSourceCleanupRetryOwnership(ctx, tx, operationID, originalID)
	}
	if matches {
		return nil
	}
	if kind == "publish_track_v1" {
		return fmt.Errorf("active publication operation requires a matching attempt: %w", ErrPublicationAdmissionConflict)
	}
	return fmt.Errorf("active cleanup operation requires a matching item: %w", ErrPublicationAdmissionConflict)
}
