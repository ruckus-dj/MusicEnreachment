package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

var errPublicationHandoffSuperseded = errors.New("publication preparation handoff superseded")

type publicationHandoffAttempt struct {
	TrackPublicationAttempt `bun:",extend"`
	Receipt                 string `bun:"handoff_receipt"`
}

func readPublicationHandoffAttempt(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) (*publicationHandoffAttempt, error) {
	var attempt publicationHandoffAttempt
	err := tx.NewRaw(`SELECT a.*, to_jsonb(a)::text AS handoff_receipt
		FROM track_publication_attempt a WHERE operation_id=? AND position_id=? AND epoch=? AND candidate_generation=?
		AND EXISTS (SELECT 1 FROM publication_namespace_state n WHERE n.singleton AND n.output_epoch=a.epoch)`,
		guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration).Scan(ctx, &attempt)
	return &attempt, err
}

const publicationAssetHandoffRoute = `id=? AND kind='publish_track_v1' AND attempt=? AND river_job_id=? AND state='queued' AND stage='queued'
	AND EXISTS (SELECT 1 FROM river_job r WHERE r.id=operation.river_job_id AND r.kind=? AND r.queue=? AND r.state='running'
		AND r.attempt=? AND r.args=jsonb_build_object('operation_id',?::text)
		AND r.attempted_at IS NOT DISTINCT FROM ?::timestamptz)`

func publicationAssetHandoffRouteArgs(guard PublicationDeliveryGuard) []any {
	return []any{guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID,
		(publication.AssetsArgs{}).Kind(), publication.AssetsQueue, guard.RiverAttempt, guard.OperationID.String(), guard.RiverAttemptedAt}
}

func writePublicationAssetHandoffExecution(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) error {
	result, err := tx.ExecContext(ctx, `UPDATE river_job SET metadata=jsonb_set(metadata,'{melotrove_publication_delivery}',
		'{"milestone":"assets_handed_off"}'::jsonb)
		WHERE id=? AND kind=? AND queue=? AND state='running' AND attempt=?
		AND args=jsonb_build_object('operation_id',?::text)
		AND attempted_at IS NOT DISTINCT FROM ?::timestamptz
		AND metadata->'melotrove_publication_delivery' IS DISTINCT FROM '{"milestone":"assets_handed_off"}'::jsonb`,
		guard.RiverJobID, (publication.AssetsArgs{}).Kind(), publication.AssetsQueue, guard.RiverAttempt,
		guard.OperationID.String(), guard.RiverAttemptedAt)
	return requirePublicationHandoffChange(result, err, "record asset handoff execution")
}

func readPublicationAssetHandoffRoute(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) (string, error) {
	var op string
	err := tx.NewRaw(`SELECT to_jsonb(operation)::text FROM operation WHERE `+publicationAssetHandoffRoute,
		publicationAssetHandoffRouteArgs(guard)...).Scan(ctx, &op)
	return op, err
}

func readPublicationHandoffHold(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) (*PublicationSourceHold, error) {
	var hold PublicationSourceHold
	err := tx.NewSelect().Model(&hold).Where("operation_id=?", guard.OperationID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read publication handoff source hold: %w", err)
	}
	return &hold, nil
}

func publicationHandoffHoldOwned(hold *PublicationSourceHold, guard PublicationDeliveryGuard) bool {
	return hold != nil && hold.OperationID == guard.OperationID && hold.ApplicationAttempt == guard.ApplicationAttempt &&
		hold.RiverJobID == guard.RiverJobID && hold.Epoch == guard.Epoch
}

func deletePublicationHandoffHold(ctx context.Context, tx bun.Tx, hold *PublicationSourceHold) error {
	if hold == nil {
		return nil
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM publication_source_hold
		WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND epoch=? AND hold_uuid=?
			AND source_root_id=? AND source_location_id=? AND work_id=? AND media_variant_id=?
			AND configured_path=? AND inventory_path=? AND relative_path=? AND size_bytes=? AND mtime=?
			AND receipt_track_source_id IS NOT DISTINCT FROM ?::uuid AND receipt_track_id IS NOT DISTINCT FROM ?::uuid`+holdReleaseWakeSQL,
		hold.OperationID, hold.ApplicationAttempt, hold.RiverJobID, hold.Epoch, hold.HoldUUID,
		hold.SourceRootID, hold.SourceLocationID, hold.WorkID, hold.MediaVariantID,
		hold.ConfiguredPath, hold.InventoryPath, hold.RelativePath, hold.SizeBytes, hold.Mtime,
		hold.ReceiptTrackSourceID, hold.ReceiptTrackID)
	return requirePublicationHandoffChange(result, err, "remove preparation hold")
}

func routePublicationAssetHandoff(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, operation string, successor int64, hold *PublicationSourceHold) error {
	result, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation
		SET river_job_id=?,updated_at=now() WHERE to_jsonb(operation)=?::jsonb AND `+publicationAssetHandoffRoute),
		append([]any{successor, operation}, publicationAssetHandoffRouteArgs(guard)...)...)
	if err := requirePublicationHandoffChange(result, err, "route preparation successor"); err != nil {
		return err
	}
	return finishPublicationHandoffHold(ctx, tx, guard, successor, hold)
}

func finishPublicationPreparationHandoff(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot, successor int64, hold *PublicationSourceHold, milestone string) error {
	if err := deletePublicationHandoffHold(ctx, tx, hold); err != nil {
		return err
	}
	// The old claim's exact delete follows the operation and River writes,
	// matching the write order of a competing pickup of this delivery.
	if _, err := tx.ExecContext(ctx, `SET CONSTRAINTS publication_execution_claim_operation_fkey DEFERRED`); err != nil {
		return fmt.Errorf("defer publication handoff claim reference: %w", err)
	}
	if err := delivery.writeOperation(ctx, tx, "river_job_id=?,state='queued',stage='queued',updated_at=now()", successor); err != nil {
		return err
	}
	if err := delivery.writeRiver(ctx, tx, milestone); err != nil {
		return err
	}
	if err := delivery.deleteClaim(ctx, tx); err != nil {
		return err
	}
	if err := finishPublicationHandoffHold(ctx, tx, delivery.guard, successor, hold); err != nil {
		return err
	}
	return delivery.checkScope(ctx, tx)
}

func finishPublicationHandoffHold(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, successor int64, hold *PublicationSourceHold) error {
	if hold != nil {
		moved := *hold
		moved.RiverJobID = successor
		result, err := tx.NewInsert().Model(&moved).Exec(ctx)
		if err := requirePublicationHandoffChange(result, err, "transfer publication preparation source hold"); err != nil {
			return err
		}
	}
	return validatePublicationOperationOwnership(ctx, tx, guard.OperationID)
}

func updatePublicationHandoffAttempt(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, attempt *publicationHandoffAttempt, set string, args ...any) error {
	// Match the entire old receipt, not just its input digest. Two candidates
	// with identical inputs may describe different private filesystem objects.
	err := tx.NewRaw(`UPDATE track_publication_attempt SET `+set+`
		WHERE operation_id=? AND position_id=? AND epoch=? AND candidate_generation=? AND phase=?
		AND to_jsonb(track_publication_attempt)=?::jsonb AND `+publicationAttemptWithoutInstall+`
		AND EXISTS (SELECT 1 FROM publication_namespace_state WHERE singleton AND output_epoch=?)
		AND (SELECT generation FROM track_publication WHERE position_id=?) IS NOT DISTINCT FROM ?::uuid
		RETURNING to_jsonb(track_publication_attempt)::text`,
		append(args, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
			attempt.Phase, attempt.Receipt, guard.Epoch, guard.ExpectedPositionID, attempt.ExpectedGeneration)...).Scan(ctx, &attempt.Receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return errPublicationHandoffSuperseded
	}
	if err != nil {
		return fmt.Errorf("update preparation attempt: %w", err)
	}
	// If the UPDATE waited behind permit creation, the original statement's
	// snapshot could not see that permit. Recheck after the actual row mutation
	// in the handoff's read-committed write transaction before routing the job.
	var writable bool
	if err := tx.NewRaw(`SELECT `+publicationAttemptWithoutInstall+` FROM track_publication_attempt WHERE operation_id=?`,
		guard.OperationID).Scan(ctx, &writable); err != nil {
		return err
	}
	if !writable {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

func requirePublicationHandoffChange(result sql.Result, err error, action string) error {
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	if count != 1 {
		return fmt.Errorf("%s: %w", action, errPublicationHandoffSuperseded)
	}
	return nil
}
