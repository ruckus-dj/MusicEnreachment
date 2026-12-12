package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// RecoverAutomaticFirstLyricsDeliveries reconciles exact owned lookups whose
// worker could not finish its handoff. A zero jobID catches up after reconnect,
// including jobs River has already pruned.
func (repository *SetupManagerRepository) RecoverAutomaticFirstLyricsDeliveries(ctx context.Context, jobID int64, client RiverInserter) error {
	var owners []struct {
		ApplyID  uuid.UUID `bun:"apply_operation_id"`
		Delivery uuid.UUID `bun:"album_delivery"`
	}
	if err := repository.db.NewRaw(`SELECT DISTINCT album.apply_operation_id,album.album_delivery
		FROM publication_automatic_album album
		JOIN publication_automatic_album_lyrics_demand demand USING (apply_operation_id,album_delivery)
		LEFT JOIN river_job job ON job.id=demand.job_id
		WHERE demand.job_id IS NOT NULL AND NOT demand.exhausted
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position p
				WHERE p.apply_operation_id=album.apply_operation_id AND p.album_delivery=album.album_delivery
					AND p.position_id=demand.position_id)
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
				WHERE p.apply_operation_id=album.apply_operation_id AND p.position_id=demand.position_id
					AND (p.done OR p.album_delivery=album.album_delivery))
			AND (job.id IS NULL OR job.state IN ('completed','cancelled','discarded')
				OR job.kind<>? OR job.queue<>?
				OR job.args->>'apply_operation_id' IS DISTINCT FROM album.apply_operation_id::text
				OR job.args->>'delivery' IS DISTINCT FROM demand.job_delivery::text
				OR job.args->>'position_id' IS DISTINCT FROM demand.position_id::text
				OR job.args->>'lookup_key' IS DISTINCT FROM demand.lookup_key)
			AND (?=0 OR demand.job_id=?)
		ORDER BY album.apply_operation_id`, (AutomaticAlbumFirstLyricsArgs{}).Kind(), publication.AssetsQueue, jobID, jobID).Scan(ctx, &owners); err != nil {
		return fmt.Errorf("find unresolved automatic first lyrics deliveries: %w", err)
	}
	var result error
	for _, owner := range owners {
		err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, owner.ApplyID, owner.Delivery)
			if err != nil || row == nil {
				return err
			}
			var changedPosition uuid.UUID
			for i := range scope {
				position := &scope[i]
				lookup := position.FirstLyricsLookup
				if position.Prerequisites != nil || lookup == nil || lookup.Exhausted ||
					lookup.JobID <= 0 || jobID != 0 && lookup.JobID != jobID {
					continue
				}
				active, err := automaticFirstLyricsDeliveryActive(ctx, tx, owner.ApplyID, position.PositionID, lookup)
				if err != nil {
					return err
				}
				if active {
					continue
				}
				fact, err := readPublicationFirstLyricsResult(ctx, tx, position.PositionID)
				if err != nil {
					return err
				}
				// Once the position has a definitive result, its old in-flight
				// lookup witness is no longer needed.
				if fact != nil {
					position.FirstLyricsLookup = nil
					if err := saveAutomaticFirstLyricsLookup(ctx, tx, row, position.PositionID, nil); err != nil {
						return err
					}
					changedPosition = position.PositionID
					continue
				}
				present, err := automaticFirstLyricsDeliveryExists(ctx, tx, owner.ApplyID, position.PositionID, lookup)
				if err != nil {
					return err
				}
				if !present {
					// The dispatcher must re-read the lookup and either
					// reuse an applicable fact or admit a replacement.
					position.FirstLyricsLookup = nil
				} else {
					lookup.JobID = 0
					lookup.Exhausted = true
				}
				if err := saveAutomaticFirstLyricsLookup(ctx, tx, row, position.PositionID, position.FirstLyricsLookup); err != nil {
					return err
				}
				changedPosition = position.PositionID
			}
			if changedPosition == uuid.Nil {
				return nil
			}
			return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, AutomaticAlbumFirstLyricsArgs{
				ApplyOperationID: owner.ApplyID, PositionID: changedPosition,
			}, client)
		})
		result = errors.Join(result, err)
	}
	return result
}

func automaticFirstLyricsDeliveryExists(ctx context.Context, tx bun.Tx, applyID, positionID uuid.UUID, lookup *automaticFirstLyricsLookup) (bool, error) {
	var exists bool
	err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM river_job WHERE id=? AND kind=? AND queue=?
		AND args->>'apply_operation_id'=? AND args->>'delivery'=? AND args->>'position_id'=? AND args->>'lookup_key'=?
	)`, lookup.JobID, (AutomaticAlbumFirstLyricsArgs{}).Kind(), publication.AssetsQueue,
		applyID.String(), lookup.JobDelivery.String(), positionID.String(), lookup.Key).Scan(ctx, &exists)
	return exists, err
}

func automaticFirstLyricsDeliveryActive(ctx context.Context, tx bun.Tx, applyID, positionID uuid.UUID, lookup *automaticFirstLyricsLookup) (bool, error) {
	// Demand retains the same registered job ID through artwork redispatch.
	// Its payload delivery may legitimately predate the current album delivery.
	var active bool
	err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM river_job WHERE id=? AND kind=? AND queue=? AND state NOT IN ('completed','cancelled','discarded')
			AND args->>'apply_operation_id'=? AND args->>'delivery'=? AND args->>'position_id'=? AND args->>'lookup_key'=?
	)`, lookup.JobID, (AutomaticAlbumFirstLyricsArgs{}).Kind(), publication.AssetsQueue,
		applyID.String(), lookup.JobDelivery.String(), positionID.String(), lookup.Key).Scan(ctx, &active)
	return active, err
}
