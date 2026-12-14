package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/uptrace/bun"
)

// RecoverInterruptedLibraryDeletionAtStartup is called before workers start.
// Terminal, missing, or previous-process running delivery is not evidence
// that an output was removed. Retain the exact scope and claim, and require
// explicit retry to verify it.
func (repository *SetupManagerRepository) RecoverInterruptedLibraryDeletionAtStartup(ctx context.Context, expected *Operation) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, expected.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if operation.Kind != LibraryDeletionOperationKind || (operation.State != "queued" && operation.State != "running") ||
			operation.RiverJobID == nil || !sameScanJobID(operation.RiverJobID, expected.RiverJobID) ||
			operation.Attempt != expected.Attempt {
			return nil
		}
		var riverState string
		var riverOwnsOperation bool
		err = tx.NewRaw(`SELECT state,kind=? AND args=jsonb_build_object('operation_id',?::text)
			FROM river_job WHERE id=? FOR UPDATE`, LibraryDeletionOperationKind, operation.ID, *operation.RiverJobID).
			Scan(ctx, &riverState, &riverOwnsOperation)
		if err == nil && !riverOwnsOperation {
			return fmt.Errorf("recover interrupted library deletion %s: mismatched River delivery", operation.ID)
		}
		if err == nil && riverState != "running" && riverState != "completed" && riverState != "cancelled" && riverState != "discarded" {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var claims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", operation.ID).For("UPDATE").Scan(ctx); err != nil {
			return err
		}
		if len(claims) > 1 {
			return fmt.Errorf("recover interrupted library deletion %s: ambiguous claims", operation.ID)
		}
		if len(claims) == 1 {
			claim := claims[0]
			if claim.ApplicationAttempt != operation.Attempt || claim.RiverJobID != *operation.RiverJobID {
				return fmt.Errorf("recover interrupted library deletion %s: mismatched claim", operation.ID)
			}
			if _, err := tx.NewRaw(`UPDATE publication_execution_claim SET state='recovery_required'
				WHERE operation_id=? AND application_attempt=? AND river_job_id=?`, operation.ID, operation.Attempt, claim.RiverJobID).Exec(ctx); err != nil {
				return err
			}
		}
		const safeError = "Library deletion was interrupted. Retry explicitly to verify and continue the confirmed scope."
		result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed',stage='deletion_recovery_required',
			safe_error=?,finished_at=now(),updated_at=now() WHERE id=?`), safeError, operation.ID).Exec(ctx)
		if err != nil {
			return err
		}
		return requireOneRow(result, "settle interrupted library deletion delivery")
	})
}
