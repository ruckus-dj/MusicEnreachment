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

func requeuePublicationSourceCleanupDeliveryTx(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard, previousState string, itemCount, completedCount int) error {
	// Each completed item has an exact durable receipt. Drop only the prefix's
	// reservations, so a fresh claim can own the untouched suffix without
	// replacing the former mutation claim or repeating its unlinks.
	if completedCount != 0 {
		deleted, err := tx.NewRaw(`DELETE FROM source_cleanup_owner WHERE operation_id=? AND item_id IN (
			SELECT id FROM source_cleanup_item WHERE operation_id=? AND mutation_claim_uuid=? AND mutation_completed_at IS NOT NULL
		)`, guard.OperationID, guard.OperationID, guard.ClaimUUID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("return publication source cleanup delivery: delete completed owners: %w", err)
		}
		if err := requireRowsAffected(deleted, int64(completedCount), "return completed source cleanup owners"); err != nil {
			return err
		}
		deleted, err = tx.NewRaw(`DELETE FROM source_cleanup_item WHERE operation_id=? AND mutation_claim_uuid=?
			AND mutation_completed_at IS NOT NULL`, guard.OperationID, guard.ClaimUUID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("return publication source cleanup delivery: delete completed items: %w", err)
		}
		if err := requireRowsAffected(deleted, int64(completedCount), "return completed source cleanup items"); err != nil {
			return err
		}
	}
	result, err := tx.NewRaw(`DELETE FROM publication_execution_claim
		WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=?
		AND claim_uuid=? AND boot_uuid=? AND delivery_token=? AND epoch=? AND state='executing'`,
		guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt,
		guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken, guard.Epoch).Exec(ctx)
	if err != nil {
		return fmt.Errorf("return publication source cleanup delivery: delete claim: %w", err)
	}
	if err := requireRowsAffected(result, 1, "return publication source cleanup claim"); err != nil {
		return err
	}

	itemState := "claimed"
	if previousState == "queued" {
		itemState = "queued"
	}
	result, err = tx.NewRaw(`UPDATE source_cleanup_item SET state='queued'
		WHERE operation_id=? AND state=? AND mutation_claim_uuid IS NULL
		AND mutation_started_at IS NULL AND mutation_completed_at IS NULL`, guard.OperationID, itemState).Exec(ctx)
	if err != nil {
		return fmt.Errorf("return publication source cleanup delivery: requeue items: %w", err)
	}
	if err := requireRowsAffected(result, int64(itemCount-completedCount), "requeue untouched source cleanup items"); err != nil {
		return err
	}
	result, err = tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='queued',stage='queued',started_at=NULL,updated_at=now()
		WHERE id=? AND kind='cleanup_publication_sources_v1' AND state=? AND attempt=? AND river_job_id=?`),
		guard.OperationID, previousState, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("return publication source cleanup delivery: update operation: %w", err)
	}
	if err := requireRowsAffected(result, 1, "return publication source cleanup operation"); err != nil {
		return err
	}
	return validatePublicationOperationOwnership(ctx, tx, guard.OperationID)
}
