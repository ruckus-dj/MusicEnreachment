package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// resumeAutomaticAlbumDispatcher advances the exact old delivery to a fresh
// one, inserts its dispatcher job, and transfers scan attribution atomically.
func resumeAutomaticAlbumDispatcher(ctx context.Context, tx bun.Tx, client RiverInserter, applyID, oldDelivery uuid.UUID) error {
	nextDelivery, err := advanceAutomaticAlbumDelivery(ctx, tx, applyID, oldDelivery)
	if err != nil || nextDelivery == uuid.Nil {
		return err
	}
	return finishAutomaticAlbumDispatcherResume(ctx, tx, client, applyID, oldDelivery, nextDelivery)
}

func advanceAutomaticAlbumDelivery(ctx context.Context, tx bun.Tx, applyID, oldDelivery uuid.UUID) (uuid.UUID, error) {
	nextDelivery := uuid.New()
	result, err := tx.NewRaw(`UPDATE publication_automatic_album SET album_delivery=?
		WHERE apply_operation_id=? AND album_delivery=?`, nextDelivery, applyID, oldDelivery).Exec(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("resume automatic album dispatcher: advance delivery: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return uuid.Nil, fmt.Errorf("resume automatic album dispatcher: read delivery change: %w", err)
	}
	if changed == 0 {
		return uuid.Nil, nil
	}
	return nextDelivery, nil
}

func finishAutomaticAlbumDispatcherResume(ctx context.Context, tx bun.Tx, client RiverInserter, applyID, oldDelivery, nextDelivery uuid.UUID) error {
	if _, err := tx.NewRaw(`DELETE FROM publication_automatic_album_position
		WHERE apply_operation_id=? AND album_delivery=? AND NOT done`, applyID, oldDelivery).Exec(ctx); err != nil {
		return fmt.Errorf("resume automatic album dispatcher: retire unresolved positions: %w", err)
	}
	job, err := client.InsertTx(ctx, tx.Tx, PublicationAutoAlbumArgs{ApplyOperationID: applyID, Delivery: nextDelivery}, automaticAlbumResumeInsertOpts())
	if err != nil {
		return fmt.Errorf("resume automatic album dispatcher: insert job: %w", err)
	}
	if job == nil || job.Job == nil {
		return errors.New("resume automatic album dispatcher: River job identity is missing")
	}
	if err := handOffAutomaticAlbumJob(ctx, tx, applyID, job.Job.ID); err != nil {
		return err
	}
	return nil
}
