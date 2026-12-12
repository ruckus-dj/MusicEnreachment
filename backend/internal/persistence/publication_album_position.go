package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type automaticAlbumPosition struct {
	PositionID  uuid.UUID `bun:"position_id"`
	CurrentData bool      `bun:"current_data"`
	Done        bool      `bun:"done"`
	Failed      bool      `bun:"failed"`
}

// Done positions survive delivery rotation; only unfinished jobs are tied to
// the current dispatcher delivery.
func readAutomaticAlbumPositions(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition) error {
	var positions []automaticAlbumPosition
	if err := tx.NewRaw(`SELECT position_id,true AS current_data,done,failed
		FROM publication_automatic_album_position WHERE apply_operation_id=? AND (done OR album_delivery=?)
		UNION ALL
		SELECT position_id,false AS current_data,done,failed
		FROM publication_automatic_album_legacy_position WHERE apply_operation_id=? AND album_delivery=?
		ORDER BY current_data`, row.ApplyOperationID, row.Delivery, row.ApplyOperationID, row.Delivery).Scan(ctx, &positions); err != nil {
		return fmt.Errorf("read automatic album positions: %w", err)
	}
	if len(positions) == 0 {
		return nil
	}
	byID := make(map[uuid.UUID]automaticAlbumPosition, len(positions))
	for _, position := range positions {
		byID[position.PositionID] = position
	}
	for i := range scope {
		if position, ok := byID[scope[i].PositionID]; ok {
			scope[i].Prerequisites = &automaticAlbumPrerequisites{
				CurrentData: position.CurrentData, Done: position.Done, Failed: position.Failed,
			}
		}
	}
	return nil
}

func insertAutomaticAlbumPosition(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, jobID int64, done, failed bool) error {
	if _, err := tx.NewRaw(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,position_id,album_delivery,position_job_id,done,failed)
		VALUES (?,?,?,NULLIF(?,0),?,?)`,
		row.ApplyOperationID, positionID, row.Delivery, jobID, done, failed).Exec(ctx); err != nil {
		return fmt.Errorf("register automatic album position: %w", err)
	}
	return nil
}

// lockAutomaticAlbumPosition pins the exact grant with a shared lock, then
// locks just the selected position. Dispatch and delivery rotation take the
// exclusive parent lock; sibling admissions do not lock one another here.
func lockAutomaticAlbumPosition(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, jobID int64) (*automaticAlbumPrerequisiteRow, error) {
	var row automaticAlbumPrerequisiteRow
	err := tx.NewRaw(`SELECT apply_operation_id,album_delivery,output_epoch,release_id
		FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?
		AND scope @> jsonb_build_array(jsonb_build_object('position_id',?::text)) FOR SHARE`,
		args.ApplyOperationID, args.Delivery, args.PositionID).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("guard automatic album position grant: %w", err)
	}
	var registeredJobID int64
	err = tx.NewRaw(`SELECT position_job_id FROM publication_automatic_album_position
		WHERE apply_operation_id=? AND position_id=? AND album_delivery=? AND position_job_id=? AND NOT done FOR UPDATE`,
		args.ApplyOperationID, args.PositionID, args.Delivery, jobID).Scan(ctx, &registeredJobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock automatic album position: %w", err)
	}
	return &row, nil
}

func completeAutomaticAlbumPosition(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, jobID int64, failed bool) error {
	result, err := tx.NewRaw(`UPDATE publication_automatic_album_position SET done=true,failed=?
		WHERE apply_operation_id=? AND position_id=? AND album_delivery=? AND position_job_id=? AND NOT done`,
		failed, args.ApplyOperationID, args.PositionID, args.Delivery, jobID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("complete automatic album position: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return fmt.Errorf("complete automatic album position: %w", errors.Join(ErrPublicationAdmissionConflict, err))
	}
	return nil
}

// Settlement runs only after a child transaction commits, avoiding an upgrade
// from its shared grant lock. The last visible completion can close the grant;
// reconnect recovery repeats this check if the worker exits between commits.
func (repository *SetupManagerRepository) finishCurrentAutomaticAlbumPositions(ctx context.Context, applyID, delivery uuid.UUID) error {
	var allDone bool
	if err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_automatic_album album WHERE apply_operation_id=? AND album_delivery=?
		AND NOT EXISTS (
			SELECT 1 FROM jsonb_array_elements(album.scope) AS scope(slot)
			WHERE NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
				WHERE p.apply_operation_id=album.apply_operation_id AND p.position_id::text=slot->>'position_id' AND p.done)
		)
	)`, applyID, delivery).Scan(ctx, &allDone); err != nil || !allDone {
		return err
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, applyID, delivery)
		if err != nil || row == nil {
			return err
		}
		return finishAutomaticAlbumPositionsTx(ctx, tx, row, scope)
	})
}
