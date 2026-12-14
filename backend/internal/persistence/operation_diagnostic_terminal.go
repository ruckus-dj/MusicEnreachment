package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

// writeTerminalOperationDiagnosticTx must run in the transaction finishing
// the business failure. A superseded worker cannot acknowledge that failure.
// Direct, non-River callers have no execution identity and do not write a slot.
func writeTerminalOperationDiagnosticTx(
	ctx context.Context,
	tx *sql.Tx,
	owner OperationDiagnosticOwner,
	jobID int64,
	facts deliverydiagnostic.Facts,
) (bool, error) {
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !tracked {
		return false, nil
	}
	if !stamp.Valid() || stamp.JobID != jobID {
		return false, fmt.Errorf("terminal operation diagnostic execution does not own the job")
	}
	if _, err := advanceDiagnosticRevision(ctx, tx, owner, stamp, diagnosticTerminal); err != nil {
		return false, fmt.Errorf("verify terminal operation diagnostic execution: %w", err)
	}
	if _, err := saveOperationDiagnostic(ctx, tx, owner, stamp, facts.Safe(), true, true, nil); err != nil {
		return false, err
	}
	return true, nil
}

// writeDetachedFailureDiagnosticTx commits the bounded River diagnostic with
// a detached job's domain outcome. The caller must already hold its exact job
// lock, because the transaction can also hold domain locks.
func writeDetachedFailureDiagnosticTx(ctx context.Context, tx *sql.Tx, jobID int64, output deliverydiagnostic.DeliveryOutput) (bool, error) {
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !tracked {
		return false, nil
	}
	if stamp.JobID != jobID {
		return false, fmt.Errorf("detached diagnostic execution does not own the job")
	}
	output.Failed = true
	saved, err := recordRiverDiagnosticOutput(ctx, tx, stamp, output)
	if err != nil {
		return false, err
	}
	if !saved {
		return false, fmt.Errorf("detached failure diagnostic execution is no longer current")
	}
	return true, nil
}
