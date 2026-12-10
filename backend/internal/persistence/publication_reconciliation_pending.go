package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// This lookup is a scheduling hint, not admission authority. Revalidation
// under the output-admission gate rejects a changed generation or a retained
// publication attempt. An attempt of any phase blocks planning for its position.
const selectPendingPublicationUpdates = `
	SELECT r.output_epoch,r.position_id,r.requested_generation AS observed_generation
	FROM publication_reconciliation_request r
	JOIN publication_namespace_state ns ON ns.singleton=true AND ns.output_epoch=r.output_epoch
	WHERE r.requested_generation>r.reconciled_generation
	  AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=r.position_id)`

// ReadPendingPublicationUpdate returns the currently actionable generation for
// this position, or nil if no work is pending or an attempt owns the position.
func (repository *SetupManagerRepository) ReadPendingPublicationUpdate(
	ctx context.Context, epoch, position uuid.UUID,
) (*PublicationReconciliationDeliveryGuard, error) {
	if epoch == uuid.Nil || position == uuid.Nil {
		return nil, errors.New("read pending publication update: epoch and position are required")
	}
	var guard PublicationReconciliationDeliveryGuard
	err := repository.db.NewRaw(selectPendingPublicationUpdates+` AND r.output_epoch=? AND r.position_id=?`,
		epoch, position).Scan(ctx, &guard)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pending publication update: %w", err)
	}
	return &guard, nil
}

// ListPendingPublicationUpdates catches up actionable work in the current epoch.
func (repository *SetupManagerRepository) ListPendingPublicationUpdates(ctx context.Context) ([]PublicationReconciliationDeliveryGuard, error) {
	var guards []PublicationReconciliationDeliveryGuard
	if err := repository.db.NewRaw(selectPendingPublicationUpdates+` ORDER BY r.position_id`).Scan(ctx, &guards); err != nil {
		return nil, fmt.Errorf("list pending publication updates: %w", err)
	}
	return guards, nil
}

func (guard PublicationReconciliationDeliveryGuard) pendingUpdate() bool {
	return guard.OperationID == uuid.Nil && guard.RiverJobID == 0
}

func (guard PublicationReconciliationDeliveryGuard) validPendingUpdate() bool {
	if guard.OutputEpoch == uuid.Nil || guard.PositionID == uuid.Nil || guard.ObservedGeneration <= 0 {
		return false
	}
	return guard.pendingUpdate() && guard.ClaimToken == uuid.Nil && guard.ApplicationAttempt == 0 &&
		guard.RiverAttempt == 0 && guard.DeliveryEpoch == 0
}

func lockPendingPublicationUpdate(ctx context.Context, tx bun.Tx, guard PublicationReconciliationDeliveryGuard) (bool, error) {
	if !guard.validPendingUpdate() {
		return false, errors.New("publication reconciliation requires a valid pending generation fence")
	}
	current, err := lockPublicationReconciliationRequest(ctx, tx, guard.OutputEpoch, guard.PositionID)
	if err != nil || !current {
		return false, err
	}
	var actionable bool
	err = tx.NewRaw(`SELECT r.requested_generation=? AND r.reconciled_generation<r.requested_generation
		AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=r.position_id)
		FROM publication_reconciliation_request r WHERE r.output_epoch=? AND r.position_id=?`,
		guard.ObservedGeneration, guard.OutputEpoch, guard.PositionID).Scan(ctx, &actionable)
	return actionable, err
}
