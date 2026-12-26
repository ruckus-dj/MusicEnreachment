package persistence

import (
	"context"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

// writeMatchingFailureDiagnosticTx is called after the registered route, job
// and operation are locked, but before consuming the delivery. Matching wakes
// can acquire the current operation binding only after middleware has started.
func writeMatchingFailureDiagnosticTx(ctx context.Context, tx bun.Tx, op *Operation, jobID int64, facts deliverydiagnostic.Facts) error {
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !tracked {
		return nil
	}
	if stamp.JobID != jobID || op.RiverJobID == nil || *op.RiverJobID != jobID {
		return fmt.Errorf("matching failure diagnostic execution does not own the job")
	}
	var checked int64
	if err := tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND state='running'
		AND attempt=? AND attempted_at=? AND (queue=? OR (queue=? AND kind='matching_evaluation_v1'))
		AND kind IN ('matching_evaluation_v1','matching_artist_calculation_v1','matching_fallback_calculation_v1')
		AND args=jsonb_build_object('operation_id', ?::text)`,
		stamp.JobID, stamp.Attempt, stamp.AttemptedAt, MatchingLocalQueue, MusicBrainzFetchQueue, op.ID.String()).Scan(ctx, &checked); err != nil {
		return fmt.Errorf("verify matching failure diagnostic execution: %w", err)
	}
	facts = facts.Safe()
	facts.FillMissing(deliverydiagnostic.Facts{
		Stage: deliverydiagnostic.StageMatching, Impact: deliverydiagnostic.ImpactFailed, NextStep: deliverydiagnostic.NextInspectLogs,
	})
	_, err := saveOperationDiagnostic(ctx, tx.Tx, OperationDiagnosticOwner{OperationID: op.ID, OperationAttempt: op.Attempt},
		stamp, facts, true, true, nil)
	return err
}
