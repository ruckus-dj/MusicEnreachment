package persistence

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const matchingRecheckActiveEpoch = `EXISTS (
	SELECT 1 FROM publication_namespace_state WHERE singleton AND output_epoch=?
) AND NOT EXISTS (SELECT 1 FROM output_reset_journal WHERE state<>'finished')`

// The legacy name is retained for result and target-check callers. Authority
// to retire comes from the exact CURRENT and association deletes, not a read.
func lockMatchingRecheckOperationRetirement(ctx context.Context, tx bun.Tx, operationID, epoch uuid.UUID) error {
	var found uuid.UUID
	err := tx.NewRaw(`SELECT p.operation_id FROM matching_local_recheck_publication p
		JOIN matching_local_recheck r ON r.id=p.recheck_id AND r.state='publishing'
		JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=p.output_epoch
		WHERE p.operation_id=? AND p.output_epoch=? AND p.same_path
			AND p.predecessor_position_id<>p.position_id AND p.committed_at IS NULL`,
		operationID, epoch).Scan(ctx, &found)
	return matchingRetirementConflict(err)
}

func readMatchingRecheckRetirementIncumbent(ctx context.Context, tx bun.Tx, recheckID uuid.UUID) (string, matchingLocalRecheckSnapshot, error) {
	var raw string
	var snapshot matchingLocalRecheckSnapshot
	if err := tx.NewRaw(`SELECT incumbent_snapshot::text FROM matching_local_recheck
		WHERE id=? AND state IN ('waiting','publishing')`, recheckID).Scan(ctx, &raw); err != nil {
		return "", snapshot, matchingRetirementConflict(err)
	}
	if err := decodeStrictJSON([]byte(raw), &snapshot); err != nil || snapshot.Version != 1 || len(snapshot.Sources) == 0 {
		return "", snapshot, ErrPublicationAdmissionConflict
	}
	return raw, snapshot, nil
}

func matchingRetirementConflict(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return err
}
