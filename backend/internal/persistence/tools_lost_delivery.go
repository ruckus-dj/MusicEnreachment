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

// RestoreLostToolsDeliveries replaces vanished tools jobs and settles terminal
// jobs whose operation is still active. The command, journal, and recovery
// stage never change. An active callback still owning a borrowed claim wins.
func (repository *SetupManagerRepository) RestoreLostToolsDeliveries(ctx context.Context, jobID int64) ([]uuid.UUID, error) {
	const pageSize = 128
	var restored []uuid.UUID
	var after uuid.UUID
	var deferredErr error
	for {
		var candidates []Operation
		err := repository.db.NewRaw(`SELECT op.id,op.kind,op.attempt,op.river_job_id,op.target_installation_id
			FROM operation op WHERE op.id>? AND op.kind IN ('install','move_tools_root')
			AND (op.state IN ('queued','running') OR (op.state='failed' AND EXISTS (
				SELECT 1 FROM tools_execution_claim c WHERE c.operation_id=op.id AND c.borrowed)))
			AND op.river_job_id IS NOT NULL AND (?=0 OR op.river_job_id=?)
			AND NOT EXISTS(SELECT 1 FROM river_job job WHERE job.id=op.river_job_id
				AND job.state NOT IN ('completed','cancelled','discarded'))
			ORDER BY op.id LIMIT ?`, after, jobID, jobID, pageSize).Scan(ctx, &candidates)
		if err != nil {
			return restored, errors.Join(deferredErr, fmt.Errorf("list lost tools deliveries: %w", err))
		}
		for i := range candidates {
			candidate := &candidates[i]
			done, err := repository.restoreLostToolsDelivery(ctx, candidate, false)
			// A blocked install remains a durable command. Catch-up can retry
			// after ordinary work releases the installation admission gate.
			if errors.Is(err, ErrToolsExecutionLeaseUnavailable) {
				deferredErr = errors.Join(deferredErr, fmt.Errorf("recover tools operation %s: %w", candidate.ID, err))
			} else if err != nil && !errors.Is(err, ErrWorkBlocksToolInstallation) && !errors.Is(err, ErrToolInstallationActive) {
				return restored, errors.Join(deferredErr, err)
			}
			if done {
				restored = append(restored, candidate.ID)
			}
			after = candidate.ID
		}
		if len(candidates) < pageSize {
			return restored, deferredErr
		}
	}
}

// RecoverClaimedToolsAtStartup leaves known deliveries to River and sends
// lost ones through the same recovery protocol as live listener catch-up.
func (repository *SetupManagerRepository) RecoverClaimedToolsAtStartup(ctx context.Context, operation *Operation) (handled, changed bool, err error) {
	if operation.RiverJobID == nil || !holdsToolsExecutionLease(ctx, operation.ID) {
		return false, false, nil
	}
	err = repository.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM tools_execution_claim WHERE operation_id=?)`, operation.ID).Scan(ctx, &handled)
	if !handled || err != nil {
		return handled, false, err
	}
	if operation.State == "failed" {
		// Retain the journal for explicit retry, even if a callback died
		// after committing failure and before relinquishing its claim.
		err = repository.AbandonToolsExecutionDelivery(ctx, operation.ID, operation.Attempt, *operation.RiverJobID, operation.Kind)
		return true, false, err
	}
	changed, err = repository.restoreLostToolsDelivery(ctx, operation, false)
	if errors.Is(err, ErrWorkBlocksToolInstallation) || errors.Is(err, ErrToolInstallationActive) {
		err = nil
	}
	return true, changed, err
}

func (repository *SetupManagerRepository) restoreLostToolsDelivery(ctx context.Context, expected *Operation, onlyMissing bool) (bool, error) {
	if !onlyMissing && !holdsToolsExecutionLease(ctx, expected.ID) {
		var borrowed bool
		if err := repository.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM tools_execution_claim WHERE operation_id=? AND borrowed)`, expected.ID).
			Scan(ctx, &borrowed); err != nil {
			return false, err
		}
		if borrowed {
			var restored bool
			err := repository.WithToolsExecutionLease(ctx, expected.ID, func(ctx context.Context) error {
				var err error
				restored, err = repository.restoreLostToolsDelivery(ctx, expected, onlyMissing)
				return err
			})
			if errors.Is(err, ErrToolsExecutionClaimHeld) || errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return restored, err
		}
	}
	var restored bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		var installation *ToolInstallation
		if expected.Kind == "install" && expected.TargetInstallationID != nil {
			// Match install finalization's lock order. A terminal installation
			// must stop holding the preparing state along with its delivery.
			if err := lockToolsMoveGateShared(ctx, tx); err != nil {
				return err
			}
			if err := lockSetupCompletion(ctx, tx); err != nil {
				return err
			}
			var kind string
			err := tx.NewRaw(`SELECT package_kind FROM tool_installation WHERE id=?`, *expected.TargetInstallationID).Scan(ctx, &kind)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			}
			if err := lockInstallationPackages(ctx, tx, kind); err != nil {
				return err
			}
			installation, err = repository.GetInstallationForUpdate(ctx, tx, *expected.TargetInstallationID)
			if err != nil {
				return err
			}
			if installation.PackageKind != kind {
				return nil
			}
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, expected.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if operation.Kind != expected.Kind || (operation.State != "queued" && operation.State != "running" && operation.State != "failed") ||
			operation.Attempt != expected.Attempt || !sameScanJobID(operation.RiverJobID, expected.RiverJobID) ||
			!sameOptionalUUID(operation.TargetInstallationID, expected.TargetInstallationID) {
			return nil
		}
		if onlyMissing && (operation.State != "queued" || operation.StartedAt != nil) {
			return nil
		}
		var state string
		var owned bool
		err = tx.NewRaw(`SELECT state,kind=? AND queue=? AND args=jsonb_build_object('operation_id',?::text)
			FROM river_job WHERE id=? FOR UPDATE`, (ToolsOperationArgs{}).Kind(), ToolsOperationQueue,
			operation.ID, operation.RiverJobID).Scan(ctx, &state, &owned)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return err
		}
		if !missing && (onlyMissing || !owned || (state != "completed" && state != "discarded" && state != "cancelled")) {
			return nil
		}
		var claim struct {
			Attempt  int
			JobID    int64  `bun:"river_job_id"`
			Kind     string `bun:"borrower"`
			Borrowed bool
		}
		err = tx.NewRaw(`SELECT attempt,river_job_id,borrower,borrowed FROM tools_execution_claim
			WHERE operation_id=? FOR UPDATE`, operation.ID).Scan(ctx, &claim)
		hasClaim := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if hasClaim && (operation.RiverJobID == nil || claim.Attempt != operation.Attempt ||
			claim.JobID != *operation.RiverJobID || claim.Kind != operation.Kind) {
			return nil
		}
		if hasClaim && claim.Borrowed {
			if !holdsToolsExecutionLease(ctx, operation.ID) {
				// The borrower may have appeared after discovery. Do not
				// try to acquire the native lease under transaction locks.
				return nil
			}
			// The operation lease proves that no callback still owns this
			// exact claim. Retain the claim and journal, not the borrower bit.
			if _, err := tx.NewRaw(`UPDATE tools_execution_claim SET borrowed=false WHERE operation_id=?`, operation.ID).Exec(ctx); err != nil {
				return err
			}
		}
		if operation.State == "failed" {
			// Failure already committed. Make explicit retry possible without
			// replaying the delivery or discarding its journal.
			restored = hasClaim && claim.Borrowed
			return nil
		}
		// A running operation must retain its exact claim: loss of the queue
		// row alone never proves that an external action did not happen.
		if operation.State == "running" && !hasClaim {
			return nil
		}
		if !missing {
			// A terminal row is not a request to repeat the operation. Keep
			// the claim for an explicit retry of the original journal.
			safe := "The tools delivery ended before the operation finished. Retry the operation to recover it."
			if state == "cancelled" {
				safe = "The tools delivery was cancelled. Retry the operation to recover it."
			} else if operation.SafeError != nil && *operation.SafeError != "" {
				safe = *operation.SafeError
			}
			updated, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed',safe_error=?,finished_at=now(),updated_at=now()
				WHERE id=?`), safe, operation.ID).Exec(ctx)
			if err != nil {
				return err
			}
			if err := requireOneRow(updated, "settle terminal tools delivery"); err != nil {
				return err
			}
			if installation != nil && installation.State == "preparing" {
				if _, err := tx.NewRaw(`UPDATE tool_installation SET state='failed',updated_at=now() WHERE id=?`, installation.ID).Exec(ctx); err != nil {
					return err
				}
			}
			restored = true
			return enqueuePendingSourceAnalysisRootWakes(ctx, tx, repository.riverInserter)
		}
		if repository.riverInserter == nil {
			return errors.New("replace lost tools delivery: River client is required")
		}
		opts := &river.InsertOpts{Queue: ToolsOperationQueue}
		if operation.Kind == "install" {
			ctx, err = reserveToolInstallation(ctx, tx.Tx)
			if err != nil {
				return err
			}
			opts = installationInsertOpts(opts)
		}
		result, err := repository.riverInserter.InsertTx(ctx, tx.Tx, ToolsOperationArgs{OperationID: operation.ID}, opts)
		if err != nil {
			return fmt.Errorf("replace lost tools delivery: %w", err)
		}
		if result == nil || result.Job == nil || result.Job.ID < 1 {
			return errors.New("replacement tools delivery has no job identity")
		}
		if hasClaim {
			updated, err := tx.NewRaw(`UPDATE tools_execution_claim SET attempt=?,river_job_id=?,claimed_at=now()
				WHERE operation_id=? AND attempt=? AND river_job_id=? AND borrower=? AND NOT borrowed`,
				operation.Attempt+1, result.Job.ID, operation.ID, operation.Attempt, operation.RiverJobID, operation.Kind).Exec(ctx)
			if err != nil {
				return err
			}
			if err := requireOneRow(updated, "rebind lost tools claim"); err != nil {
				return err
			}
		}
		updated, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET attempt=attempt+1,river_job_id=?,safe_error=NULL,updated_at=now() WHERE id=?`),
			result.Job.ID, operation.ID).Exec(ctx)
		if err != nil {
			return err
		}
		if err := requireOneRow(updated, "rebind lost tools operation"); err != nil {
			return err
		}
		restored = true
		return nil
	})
	return restored && err == nil, err
}
