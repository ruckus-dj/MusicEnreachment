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
	err := tx.NewRaw(`SELECT position_id,edition_id,COALESCE(job_id,0) AS job_id,exhausted,fallback,
		COALESCE(mb_checkpoint->>'stage','') AS media_stage,mb_operation_id,mb_attempt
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
func retireAutomaticFirstLyricsLookup(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, old automaticFirstLyricsLookup, exhausted bool) error {
	result, err := tx.NewRaw(`UPDATE publication_automatic_album_lyrics_demand d
		SET lookup_key=CASE WHEN ? THEN d.lookup_key END,job_id=NULL,job_delivery=NULL,exhausted=?
		FROM publication_automatic_album album
		WHERE album.apply_operation_id=d.apply_operation_id AND album.album_delivery=d.album_delivery
		AND d.apply_operation_id=? AND d.album_delivery=? AND d.position_id=?
		AND album.release_id=? AND album.output_epoch=?
		AND d.lookup_key=? AND d.job_id=? AND d.job_delivery=? AND NOT d.exhausted
		AND `+automaticAlbumDispatchPositionAvailableSQL,
		exhausted, exhausted, row.ApplyOperationID, row.Delivery, positionID, row.ReleaseID, row.OutputEpoch,
		old.Key, old.JobID, old.JobDelivery).Exec(ctx)
	return checkAutomaticAlbumDispatchWrite(result, err, "retire automatic first lyrics lookup")
}
