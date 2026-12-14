package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Ownership is independent of demand: changing an attempt must not take
// the request row that a concurrent producer needs to leave the next turn.
const advanceReleasedOwnersSQL = `INSERT INTO publication_owner_revision AS r(position_id,revision)
	SELECT DISTINCT position_id,1 FROM released ORDER BY position_id
	ON CONFLICT (position_id) DO UPDATE SET revision=r.revision+1`

const releasePublicationAttemptSQL = `WITH released AS (
	DELETE FROM track_publication_attempt WHERE operation_id=? RETURNING position_id
) ` + advanceReleasedOwnersSQL

func advancePublicationOwner(ctx context.Context, tx bun.Tx, position uuid.UUID) error {
	result, err := tx.NewRaw(`INSERT INTO publication_owner_revision AS r(position_id,revision)
		VALUES (?,1) ON CONFLICT (position_id) DO UPDATE SET revision=r.revision+1`, position).Exec(ctx)
	if err != nil {
		return fmt.Errorf("advance publication owner: %w", err)
	}
	return requireRowsAffected(result, 1, "advance publication owner")
}

func advanceManualPosition(ctx context.Context, tx bun.Tx, position uuid.UUID) error {
	result, err := tx.NewRaw(`INSERT INTO manual_track_revision AS r(track_id)
		SELECT track_id FROM release_track WHERE id=?
		ON CONFLICT (track_id) DO UPDATE SET revision=r.revision+1`, position).Exec(ctx)
	if err != nil {
		return fmt.Errorf("advance manual position: %w", err)
	}
	return requireRowsAffected(result, 1, "advance manual position")
}

func advancePublicationCurrent(ctx context.Context, tx bun.Tx, position uuid.UUID) error {
	if err := advancePublicationOwner(ctx, tx, position); err != nil {
		return err
	}
	if err := advanceManualPosition(ctx, tx, position); err != nil {
		return err
	}
	return notifyLibraryTargetQuery(ctx, tx, true, false, `SELECT 'release'::text,release_id FROM release_track WHERE id=?`, position)
}
