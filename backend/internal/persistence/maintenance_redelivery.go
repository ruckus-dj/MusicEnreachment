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

const ToolsOperationQueue = "tools"

// ToolsOperationArgs names a confirmed installation or root-move command.
type ToolsOperationArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (ToolsOperationArgs) Kind() string { return "operation_v1" }

func (ToolsOperationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: ToolsOperationQueue}
}

// RestoreMissingMaintenanceDelivery replaces a missing job, not its command.
// It must never retire a claim or treat delivery loss as proof that no native
// action took place. Staged analysis cleanup has its own recovery protocol.
func (repository *SetupManagerRepository) RestoreMissingMaintenanceDelivery(ctx context.Context, expected *Operation) (bool, error) {
	var args river.JobArgs
	queue := MaintenanceQueue
	switch expected.Kind {
	case "install", "move_tools_root":
		args, queue = ToolsOperationArgs{expected.ID}, ToolsOperationQueue
	case LibraryDeletionOperationKind:
		args = LibraryDeletionOperationArgs{expected.ID}
	case ObsoletePublicationOutputCleanupOperationKind:
		args = ObsoletePublicationOutputCleanupJobArgs{expected.ID}
	case "cleanup_publication_sources_v1":
		args = publicationSourceCleanupJobArgs{expected.ID}
	case "retry_publication_sources_v1":
		args = publicationSourceCleanupRetryJobArgs{expected.ID}
	default:
		return false, nil
	}

	var restored bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		// The operation and ordered item/owner rows fence this rebinding. It
		// preserves the source reservation and only replaces its delivery.
		if expected.Kind == "cleanup_publication_sources_v1" || expected.Kind == "retry_publication_sources_v1" {
			if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
				return err
			}
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, expected.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if operation.Kind != expected.Kind || operation.State != "queued" || operation.StartedAt != nil ||
			operation.Attempt != expected.Attempt || !sameScanJobID(operation.RiverJobID, expected.RiverJobID) {
			return nil
		}
		var occupied bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM river_job WHERE id=?)
			OR EXISTS(SELECT 1 FROM publication_execution_claim WHERE operation_id=?)
			OR EXISTS(SELECT 1 FROM tools_execution_claim WHERE operation_id=?
				AND NOT (attempt=? AND river_job_id IS NOT DISTINCT FROM ?::bigint AND borrower=? AND NOT borrowed))`,
			operation.RiverJobID, operation.ID, operation.ID, operation.Attempt, operation.RiverJobID, operation.Kind).
			Scan(ctx, &occupied); err != nil || occupied {
			return err
		}

		var owners []SourceCleanupOwner
		switch operation.Kind {
		case "cleanup_publication_sources_v1":
			owners, err = detachUnstartedSourceCleanupOwners(ctx, tx, operation)
			if err != nil || len(owners) == 0 {
				return err
			}
		case "retry_publication_sources_v1":
			var unused bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM source_cleanup_explicit_retry WHERE recovery_operation_id=?
				AND consumed_application_attempt IS NULL AND consumed_river_job_id IS NULL AND consumed_claim_uuid IS NULL)`,
				operation.ID).Scan(ctx, &unused); err != nil || !unused {
				return err
			}
		case ObsoletePublicationOutputCleanupOperationKind:
			var retained bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM obsolete_publication_output_cleanup WHERE operation_id=? AND state='queued')`,
				operation.ID).Scan(ctx, &retained); err != nil || !retained {
				return err
			}
		}
		if repository.riverInserter == nil {
			return errors.New("replace missing maintenance delivery: River client is required")
		}
		options := &river.InsertOpts{Queue: queue}
		if operation.Kind == "install" {
			ctx, err = reserveToolInstallation(ctx, tx.Tx)
			if err != nil {
				return err
			}
			options = installationInsertOpts(options)
		}
		result, err := repository.riverInserter.InsertTx(ctx, tx.Tx, args, options)
		if err != nil {
			return fmt.Errorf("replace missing maintenance delivery: %w", err)
		}
		if result == nil || result.Job == nil || result.Job.ID < 1 {
			return errors.New("replacement maintenance delivery has no job identity")
		}
		if queue == ToolsOperationQueue {
			if _, err := tx.NewRaw(`UPDATE tools_execution_claim SET attempt=?,river_job_id=?,claimed_at=now()
				WHERE operation_id=? AND attempt=? AND river_job_id=? AND borrower=? AND NOT borrowed`,
				operation.Attempt+1, result.Job.ID, operation.ID, operation.Attempt, operation.RiverJobID, operation.Kind).Exec(ctx); err != nil {
				return fmt.Errorf("rebind tools recovery claim: %w", err)
			}
		}
		updated, err := tx.NewRaw(`UPDATE operation SET attempt=attempt+1,river_job_id=?,updated_at=now() WHERE id=?`,
			result.Job.ID, operation.ID).Exec(ctx)
		if err != nil {
			return err
		}
		if err := requireOneRow(updated, "replace maintenance delivery fence"); err != nil {
			return err
		}
		for i := range owners {
			owners[i].ApplicationAttempt = operation.Attempt + 1
			owners[i].RiverJobID = result.Job.ID
		}
		if len(owners) > 0 {
			if _, err := tx.NewInsert().Model(&owners).Exec(ctx); err != nil {
				return fmt.Errorf("rebind source cleanup owners: %w", err)
			}
		}
		restored = true
		return nil
	})
	return restored && err == nil, err
}

// The owner FK includes the operation's delivery identity. Retain the complete
// owner set (including its UUIDs) during the atomic change of that identity.
func detachUnstartedSourceCleanupOwners(ctx context.Context, tx bun.Tx, operation *Operation) ([]SourceCleanupOwner, error) {
	var items []SourceCleanupItem
	if err := tx.NewSelect().Model(&items).Where("operation_id=?", operation.ID).Order("id").For("UPDATE").Scan(ctx); err != nil {
		return nil, err
	}
	if operation.Stage != "queued" || operation.RiverJobID == nil || len(items) == 0 {
		return nil, nil
	}
	for _, item := range items {
		if item.State != "queued" || item.MutationClaimUUID != nil || item.MutationStartedAt != nil || item.MutationCompletedAt != nil {
			return nil, nil
		}
	}
	var owners []SourceCleanupOwner
	if err := tx.NewSelect().Model(&owners).Where("operation_id=?", operation.ID).Order("item_id").For("UPDATE").Scan(ctx); err != nil {
		return nil, err
	}
	if len(items) != len(owners) {
		return nil, nil
	}
	for i, owner := range owners {
		if owner.ItemID != items[i].ID || owner.ApplicationAttempt != operation.Attempt || owner.RiverJobID != *operation.RiverJobID {
			return nil, nil
		}
	}
	deleted, err := tx.NewDelete().Model((*SourceCleanupOwner)(nil)).Where("operation_id=?", operation.ID).Exec(ctx)
	if err != nil {
		return nil, err
	}
	return owners, requireRowsAffected(deleted, int64(len(owners)), "detach source cleanup delivery fence")
}

// CatchUpMissingMaintenanceDeliveries makes missing queued work discoverable
// after startup and listener reconnects. Page by identity because a retained
// claim can deliberately prevent repair of one candidate.
func (repository *SetupManagerRepository) CatchUpMissingMaintenanceDeliveries(ctx context.Context, jobID int64) error {
	const pageSize = 128
	var after uuid.UUID
	for {
		var candidates []Operation
		err := repository.db.NewRaw(`SELECT op.id,op.kind,op.attempt,op.river_job_id FROM operation op
			WHERE op.id>? AND op.state='queued' AND op.started_at IS NULL
			AND op.kind IN ('install','move_tools_root','cleanup_publication_sources_v1','retry_publication_sources_v1',?,?)
			AND (?=0 OR op.river_job_id=?)
			AND NOT EXISTS(SELECT 1 FROM river_job WHERE id=op.river_job_id)
			ORDER BY op.id LIMIT ?`, after, LibraryDeletionOperationKind, ObsoletePublicationOutputCleanupOperationKind, jobID, jobID, pageSize).
			Scan(ctx, &candidates)
		if err != nil {
			return fmt.Errorf("list maintenance operations missing delivery: %w", err)
		}
		for i := range candidates {
			if _, err := repository.RestoreMissingMaintenanceDelivery(ctx, &candidates[i]); err != nil &&
				!errors.Is(err, ErrWorkBlocksToolInstallation) && !errors.Is(err, ErrToolInstallationActive) {
				return err
			}
			after = candidates[i].ID
		}
		if len(candidates) < pageSize {
			return nil
		}
	}
}
