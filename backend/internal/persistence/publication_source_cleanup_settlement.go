package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// SettlePublicationSourceCleanup releases a completed cleanup delivery. It
// acknowledges the durable unlink frontier only; it does not re-authorize or
// perform filesystem mutation, nor does it change source inventory or links.
func (repository *SetupManagerRepository) SettlePublicationSourceCleanup(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard) (bool, error) {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 || guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" || guard.Epoch == uuid.Nil || guard.PositionID == uuid.Nil {
		return false, fmt.Errorf("settle publication source cleanup: invalid delivery guard")
	}
	settled := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("settle publication source cleanup: acquire output gate: %w", err)
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
			return fmt.Errorf("settle publication source cleanup: read output epoch: %w", err)
		}
		if epoch != guard.Epoch {
			return nil
		}
		var positionID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=?`, guard.PositionID).Scan(ctx, &positionID); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("settle publication source cleanup: read position: %w", err)
		}

		var operation cleanupDeliveryOperation
		if err := tx.NewRaw(readCleanupDeliveryOperationSQL, guard.OperationID).Scan(ctx, &operation); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("settle publication source cleanup: read operation: %w", err)
		}
		var summary publicationSourceCleanupOperationSnapshot
		if err := decodeStrictJSON(operation.InputSnapshot, &summary); err != nil {
			return fmt.Errorf("settle publication source cleanup: decode operation snapshot: %w", err)
		}
		if operation.Kind != "cleanup_publication_sources_v1" || operation.State != "running" || operation.Attempt != guard.ApplicationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != guard.RiverJobID || summary.Version != 1 || summary.PositionID != guard.PositionID || summary.OutputEpoch != guard.Epoch {
			return nil
		}

		var items []cleanupDeliveryItem
		if err := tx.NewRaw(readCleanupDeliveryItemsSQL, guard.OperationID).Scan(ctx, &items); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("settle publication source cleanup: read items: %w", err)
		}
		if len(items) == 0 {
			return nil
		}
		var owners []cleanupDeliveryOwner
		if err := tx.NewRaw(readCleanupDeliveryOwnersSQL, guard.OperationID).Scan(ctx, &owners); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("settle publication source cleanup: read owners: %w", err)
		}
		if len(owners) != len(items) {
			return nil
		}
		for i, item := range items {
			owner := owners[i]
			if item.ID == uuid.Nil || item.OperationID != guard.OperationID || item.PositionID != guard.PositionID || item.Epoch != guard.Epoch || item.PublicationGeneration == uuid.Nil || item.State != "claimed" || len(item.SourceSnapshot) == 0 || item.BorrowerRevision == nil || *item.BorrowerRevision == uuid.Nil || item.MutationClaimUUID == nil || *item.MutationClaimUUID != guard.ClaimUUID || item.MutationStartedAt == nil || item.MutationStartedAt.IsZero() || item.MutationCompletedAt == nil || item.MutationCompletedAt.Before(*item.MutationStartedAt) {
				return nil
			}
			var frozen publicationSourceCleanupSnapshot
			if err := decodeStrictJSON(item.SourceSnapshot, &frozen); err != nil {
				return fmt.Errorf("settle publication source cleanup: decode frozen source identity: %w", err)
			}
			if frozen.Version != 1 || frozen.WorkID == uuid.Nil || frozen.SourceRootID == uuid.Nil || frozen.SourceLocationID == uuid.Nil || frozen.MediaVariantID == uuid.Nil || frozen.ConfiguredPath == "" || frozen.RelativePath == "" {
				return nil
			}
			if owner.ItemID != item.ID || owner.OperationID != guard.OperationID || owner.ApplicationAttempt != guard.ApplicationAttempt || owner.RiverJobID != guard.RiverJobID || owner.OwnerUUID == uuid.Nil || owner.SourceRootID != frozen.SourceRootID || owner.SourceLocationID != frozen.SourceLocationID || owner.WorkID != frozen.WorkID {
				return nil
			}
		}

		var riverKind, riverState string
		var riverAttempt int
		var riverArgs []byte
		if err := tx.NewRaw(readCleanupDeliveryRiverSQL, guard.RiverJobID).Scan(ctx, &riverKind, &riverState, &riverAttempt, &riverArgs); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("settle publication source cleanup: read River job: %w", err)
		}
		var args publicationSourceCleanupJobArgs
		if err := decodeStrictJSON(riverArgs, &args); err != nil {
			return fmt.Errorf("settle publication source cleanup: decode River args: %w", err)
		}
		if riverKind != args.Kind() || riverState != "running" || riverAttempt != guard.RiverAttempt || args.OperationID != guard.OperationID {
			return nil
		}

		var claims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", guard.OperationID).Order("application_attempt ASC").Scan(ctx); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("settle publication source cleanup: read execution claims: %w", err)
		}
		if len(claims) != 1 || claims[0].State != "executing" || !publicationSourceCleanupClaimMatches(claims[0], guard) {
			return nil
		}

		if err := transitionCleanupDeliveryTx(ctx, tx, guard, operation, riverArgs, items, owners, 1,
			`state='succeeded',stage='finished',finished_at=now(),updated_at=now(),safe_error=NULL`); err != nil {
			return err
		}
		if err := deleteCleanupDeliveryItemsTx(ctx, tx, guard.OperationID, items, owners); err != nil {
			return err
		}
		if err := releaseCleanupDeliveryClaimTx(ctx, tx, guard, 1); err != nil {
			return err
		}
		if err := verifyCleanupDeliveryRiverTx(ctx, tx, guard, riverArgs); err != nil {
			return err
		}
		settled = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return settled, nil
}
