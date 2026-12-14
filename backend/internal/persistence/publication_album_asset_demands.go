package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func readAutomaticAlbumAssetDemands(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, scope []automaticAlbumScopePosition) error {
	var err error
	row.FirstCoverDemand, err = readAutomaticFirstCoverDemand(ctx, tx, row)
	if err != nil {
		return err
	}

	var lookups []automaticFirstLyricsLookup
	if err := tx.NewRaw(`SELECT position_id,lookup_key,COALESCE(job_id,0) AS job_id,COALESCE(job_delivery,?) AS job_delivery,exhausted
		FROM publication_automatic_album_lyrics_demand
		WHERE apply_operation_id=? AND album_delivery=? AND lookup_key IS NOT NULL`,
		uuid.Nil, row.ApplyOperationID, row.Delivery).Scan(ctx, &lookups); err != nil {
		return fmt.Errorf("read automatic album lyrics demands: %w", err)
	}
	for _, entry := range lookups {
		if position := automaticAlbumLyricsDemandAt(scope, entry.PositionID); position != nil {
			position.FirstLyricsLookup = &entry
		}
	}
	return nil
}

func readAutomaticFirstCoverDemand(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow) (*automaticFirstCoverDemand, error) {
	var cover automaticFirstCoverDemand
	err := tx.NewRaw(`SELECT position_id,edition_id,COALESCE(job_id,0) AS job_id,exhausted,fallback
		FROM publication_automatic_album_cover_demand WHERE apply_operation_id=? AND album_delivery=?`,
		row.ApplyOperationID, row.Delivery).Scan(ctx, &cover)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read automatic album cover demand: %w", err)
	}
	return &cover, nil
}

// Keep the durable demand marker even when its query has been released.
func saveAutomaticFirstLyricsLookup(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, lookup *automaticFirstLyricsLookup) error {
	var key any
	var jobID, jobDelivery any
	var exhausted bool
	if lookup != nil {
		key, exhausted = lookup.Key, lookup.Exhausted
		if lookup.JobID > 0 {
			jobID, jobDelivery = lookup.JobID, lookup.JobDelivery
		}
	}
	_, err := tx.NewRaw(`UPDATE publication_automatic_album_lyrics_demand
		SET lookup_key=?,job_id=?,job_delivery=?,exhausted=?
		WHERE apply_operation_id=? AND album_delivery=? AND position_id=?`,
		key, jobID, jobDelivery, exhausted, row.ApplyOperationID, row.Delivery, positionID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("save automatic first lyrics lookup: %w", err)
	}
	return nil
}
