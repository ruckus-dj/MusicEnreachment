package persistence

import (
	"context"
	"fmt"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

func matchesSourceCleanupCompletion(ctx context.Context, tx bun.Tx, source publicationSourceCleanupSnapshot) (bool, error) {
	mtime, err := time.Parse(time.RFC3339Nano, source.Mtime)
	if err != nil {
		return false, fmt.Errorf("check retained source cleanup completion: parse mtime: %w", err)
	}
	var recorded bool
	err = tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM source_cleanup_completion
		WHERE work_id=? AND source_root_id=? AND source_location_id=? AND media_variant_id=?
		AND configured_path=? AND inventory_path=? AND relative_path=? AND size_bytes=? AND mtime=?
		AND kind='native_removed')`, source.WorkID, source.SourceRootID, source.SourceLocationID, source.MediaVariantID,
		source.ConfiguredPath, source.InventoryPath, source.RelativePath, source.SizeBytes,
		fileversion.NormalizeMTime(mtime)).Scan(ctx, &recorded)
	if err != nil {
		return false, fmt.Errorf("check retained source cleanup completion: %w", err)
	}
	return recorded, nil
}

func requeuePublicationSourceCleanupDeliveryTx(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard, previousState string, remainingItems, completedItems []cleanupDeliveryItem, completedOwners []cleanupDeliveryOwner) error {
	// Each completed item has an exact durable receipt. Drop only the prefix's
	// reservations, so a fresh claim can own the untouched suffix without
	// replacing the former mutation claim or repeating its unlinks.
	if err := deleteCleanupDeliveryItemsTx(ctx, tx, guard.OperationID, completedItems, completedOwners); err != nil {
		return err
	}
	if previousState == "running" {
		// The guarded caller admits only unstarted items or an exact start
		// matched by its process-local no-mutation proof into this suffix.
		result, err := tx.NewRaw(`UPDATE source_cleanup_item i SET state='queued',mutation_claim_uuid=NULL,mutation_started_at=NULL
			WHERE operation_id=? AND to_jsonb(i)::text IN (?)`, guard.OperationID, bun.List(cleanupDeliveryItemWitnesses(remainingItems))).Exec(ctx)
		if err != nil {
			return fmt.Errorf("return publication source cleanup delivery: requeue items: %w", err)
		}
		if err := requireRowsAffected(result, int64(len(remainingItems)), "requeue untouched source cleanup items"); err != nil {
			return err
		}
	}
	if err := releaseCleanupDeliveryClaimTx(ctx, tx, guard, 1); err != nil {
		return err
	}
	return validatePublicationOperationOwnership(ctx, tx, guard.OperationID)
}
