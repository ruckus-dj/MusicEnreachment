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
	var owners []uuid.UUID
	if err := repository.db.NewRaw(`SELECT DISTINCT album.apply_operation_id
		FROM publication_automatic_album album
		CROSS JOIN LATERAL jsonb_array_elements(album.scope) AS scope(position)
		LEFT JOIN river_job job ON job.id=(scope.position->'first_lyrics_lookup'->>'job_id')::bigint
		WHERE (scope.position->'first_lyrics_lookup'->>'job_id')::bigint > 0
			AND NOT COALESCE((scope.position->'first_lyrics_lookup'->>'exhausted')::boolean,false)
			AND scope.position->'prerequisites' IS NULL
			AND (job.id IS NULL OR job.state IN ('completed','cancelled','discarded')
				OR job.kind<>? OR job.queue<>?
				OR job.args->>'apply_operation_id' IS DISTINCT FROM album.apply_operation_id::text
				OR job.args->>'position_id' IS DISTINCT FROM scope.position->>'position_id'
				OR job.args->>'lookup_key' IS DISTINCT FROM scope.position->'first_lyrics_lookup'->>'key')
			AND (?=0 OR (scope.position->'first_lyrics_lookup'->>'job_id')::bigint=?)
		ORDER BY album.apply_operation_id`, (AutomaticAlbumFirstLyricsArgs{}).Kind(), publication.AssetsQueue, jobID, jobID).Scan(ctx, &owners); err != nil {
		return fmt.Errorf("find unresolved automatic first lyrics deliveries: %w", err)
	}
	var result error
	for _, owner := range owners {
		err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			delivery, err := automaticAlbumFirstLyricsDelivery(ctx, tx, owner, true)
			if err != nil || delivery == uuid.Nil {
				return err
			}
			row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, owner, delivery)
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
				active, err := automaticFirstLyricsDeliveryActive(ctx, tx, owner, position.PositionID, lookup)
				if err != nil {
					return err
				}
				if active {
					continue
				}
				fact, err := readPublicationFirstLyricsResult(ctx, tx, position.PositionID, lookup.Key)
				if err != nil {
					return err
				}
				// Retire the delivery, not the key. A definitive fact is
				// independent of this attempt and wins over its terminal state.
				present, err := automaticFirstLyricsDeliveryExists(ctx, tx, owner, position.PositionID, lookup)
				if err != nil {
					return err
				}
				if !present && fact == nil {
					// The dispatcher must re-read the lookup and either
					// reuse an applicable fact or admit a replacement.
					position.FirstLyricsLookup = nil
				} else {
					lookup.JobID = 0
					lookup.Exhausted = fact == nil
				}
				changedPosition = position.PositionID
			}
			if changedPosition == uuid.Nil {
				return nil
			}
			if err := saveAutomaticAlbumPrerequisites(ctx, tx, row, scope); err != nil {
				return err
			}
			return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, AutomaticAlbumFirstLyricsArgs{
				ApplyOperationID: owner, PositionID: changedPosition,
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
		AND args->>'apply_operation_id'=? AND args->>'position_id'=? AND args->>'lookup_key'=?
	)`, lookup.JobID, (AutomaticAlbumFirstLyricsArgs{}).Kind(), publication.AssetsQueue,
		applyID.String(), positionID.String(), lookup.Key).Scan(ctx, &exists)
	return exists, err
}

func automaticFirstLyricsDeliveryActive(ctx context.Context, tx bun.Tx, applyID, positionID uuid.UUID, lookup *automaticFirstLyricsLookup) (bool, error) {
	// Scope retains the same registered job ID through artwork redispatch.
	// Its payload delivery may legitimately predate the current album delivery.
	var active bool
	err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM river_job WHERE id=? AND kind=? AND queue=? AND state NOT IN ('completed','cancelled','discarded')
			AND args->>'apply_operation_id'=? AND args->>'position_id'=? AND args->>'lookup_key'=?
	)`, lookup.JobID, (AutomaticAlbumFirstLyricsArgs{}).Kind(), publication.AssetsQueue,
		applyID.String(), positionID.String(), lookup.Key).Scan(ctx, &active)
	return active, err
}
