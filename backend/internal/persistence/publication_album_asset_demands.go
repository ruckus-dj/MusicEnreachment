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
	row.FirstCoverDemand, err = readAutomaticFirstCoverDemand(ctx, tx, row, false)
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

func readAutomaticFirstCoverDemand(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, lock bool) (*automaticFirstCoverDemand, error) {
	query := `SELECT position_id,edition_id,COALESCE(job_id,0) AS job_id,exhausted,fallback
		FROM publication_automatic_album_cover_demand WHERE apply_operation_id=? AND album_delivery=?`
	if lock {
		query += ` FOR UPDATE`
	}
	var cover automaticFirstCoverDemand
	err := tx.NewRaw(query, row.ApplyOperationID, row.Delivery).Scan(ctx, &cover)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read automatic album cover demand: %w", err)
	}
	return &cover, nil
}

func lockAutomaticFirstLyricsLookup(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID) (*automaticFirstLyricsLookup, error) {
	// The caller pins the grant without excluding sibling lookups. Dispatcher
	// admission takes the exclusive grant lock before changing position state.
	var lookup automaticFirstLyricsLookup
	err := tx.NewRaw(`SELECT d.position_id,d.lookup_key,d.job_id,d.job_delivery,d.exhausted
		FROM publication_automatic_album_lyrics_demand d
		WHERE d.apply_operation_id=? AND d.album_delivery=? AND d.position_id=?
			AND d.job_id IS NOT NULL AND NOT d.exhausted
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
				WHERE p.apply_operation_id=d.apply_operation_id AND p.position_id=d.position_id
					AND (p.done OR p.album_delivery=d.album_delivery))
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position p
				WHERE p.apply_operation_id=d.apply_operation_id AND p.album_delivery=d.album_delivery AND p.position_id=d.position_id)
		FOR UPDATE OF d`, row.ApplyOperationID, row.Delivery, positionID).Scan(ctx, &lookup)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock automatic first lyrics lookup: %w", err)
	}
	return &lookup, nil
}

func saveAutomaticFirstCoverDemand(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, demand automaticFirstCoverDemand) error {
	_, err := tx.NewRaw(`INSERT INTO publication_automatic_album_cover_demand
		(apply_operation_id,album_delivery,position_id,edition_id,job_id,exhausted,fallback)
		VALUES (?,?,?,?,NULLIF(?,0),?,?)
		ON CONFLICT (apply_operation_id,album_delivery) DO UPDATE SET
			position_id=EXCLUDED.position_id,edition_id=EXCLUDED.edition_id,job_id=EXCLUDED.job_id,
			exhausted=EXCLUDED.exhausted,fallback=EXCLUDED.fallback`,
		row.ApplyOperationID, row.Delivery, demand.PositionID, demand.EditionID,
		demand.JobID, demand.Exhausted, demand.Fallback).Exec(ctx)
	if err != nil {
		return fmt.Errorf("save automatic first cover demand: %w", err)
	}
	return nil
}

func registerAutomaticFirstLyricsLookup(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, lookup automaticFirstLyricsLookup) error {
	_, err := tx.NewRaw(`INSERT INTO publication_automatic_album_lyrics_demand
		(apply_operation_id,album_delivery,position_id,demanded,lookup_key,job_id,job_delivery,exhausted)
		VALUES (?,?,?,true,?,?,?,false)
		ON CONFLICT (apply_operation_id,album_delivery,position_id) DO UPDATE SET
			demanded=true,lookup_key=EXCLUDED.lookup_key,job_id=EXCLUDED.job_id,
			job_delivery=EXCLUDED.job_delivery,exhausted=false`,
		row.ApplyOperationID, row.Delivery, positionID, lookup.Key, lookup.JobID, lookup.JobDelivery).Exec(ctx)
	if err != nil {
		return fmt.Errorf("register automatic first lyrics lookup: %w", err)
	}
	return nil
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
