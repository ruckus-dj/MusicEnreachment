package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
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

// The position ledger is the write target. The assignment and job predicate
// are fixed by the caller (completion or recovery), never by job arguments.
func changeAutomaticAlbumPosition(ctx context.Context, tx bun.Tx, args AutomaticAlbumPositionArgs, jobID int64,
	assignment string, value any, jobProof string, jobArgs []any) (*automaticAlbumPrerequisiteRow, error) {
	var row automaticAlbumPrerequisiteRow
	queryArgs := append([]any{value, args.ApplyOperationID, args.Delivery, args.PositionID, jobID}, jobArgs...)
	err := tx.NewRaw(`UPDATE publication_automatic_album_position AS p SET `+assignment+
		automaticAlbumPositionGrantProof+jobProof+`
		RETURNING album.apply_operation_id,album.album_delivery,album.output_epoch,album.release_id`,
		queryArgs...).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPublicationAlbumDeliveryStale
	}
	if err != nil {
		return nil, fmt.Errorf("consume ready automatic album position: %w",
			deliverydiagnostic.WithDatabaseAction(err, deliverydiagnostic.UpdateAutomaticAlbumPosition))
	}
	return &row, nil
}

// An UPDATE that waited rechecks its target, but not a fresh snapshot of its
// joined rows. Check the grant and job again before committing any side effects.
func recheckAutomaticAlbumPositionAuthority(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, jobProof string, jobArgs []any) error {
	args := append([]any{row.ApplyOperationID, row.Delivery, row.ReleaseID, row.OutputEpoch, positionID}, jobArgs...)
	var current bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_automatic_album
		WHERE apply_operation_id=? AND album_delivery=? AND release_id=? AND output_epoch=?
		AND scope @> jsonb_build_array(jsonb_build_object('position_id',?::text)) AND `+jobProof+`)`, args...).Scan(ctx, &current); err != nil {
		return fmt.Errorf("recheck automatic album position authority: %w", err)
	}
	if !current {
		return ErrPublicationAlbumDeliveryStale
	}
	return nil
}

// Settlement runs only after a child transaction commits. The last visible completion can close the grant;
// reconnect recovery repeats this check if the worker exits between commits.
func (repository *SetupManagerRepository) finishCurrentAutomaticAlbumPositions(ctx context.Context, applyID, delivery uuid.UUID) error {
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row := automaticAlbumPrerequisiteRow{ApplyOperationID: applyID, Delivery: delivery}
		var failed bool
		err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM publication_automatic_album_position p
			WHERE p.apply_operation_id=album.apply_operation_id AND p.done AND p.failed
			AND album.scope @> jsonb_build_array(jsonb_build_object('position_id',p.position_id::text)))
			FROM publication_automatic_album album WHERE apply_operation_id=? AND album_delivery=?
			AND `+automaticAlbumAllPositionsDone, applyID, delivery).Scan(ctx, &failed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return closeAutomaticAlbumPositionsChecked(ctx, tx, &row, failed, automaticAlbumAllPositionsDone, nil)
	})
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return nil
	}
	return err
}

const automaticAlbumAllPositionsDone = `jsonb_array_length(album.scope)>0 AND NOT EXISTS (
	SELECT 1 FROM jsonb_array_elements(album.scope) AS scope(slot)
	WHERE NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
		WHERE p.apply_operation_id=album.apply_operation_id AND p.position_id::text=slot->>'position_id' AND p.done))`
