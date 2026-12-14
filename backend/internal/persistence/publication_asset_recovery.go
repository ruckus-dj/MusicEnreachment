package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// Some older retained grants do not determine their original delivery route.
// The same eligibility predicate applies to standalone and terminal recovery.
const missingPublicationDeliveryRoute = `(a.current_first_scope IS NOT NULL OR jsonb_exists(a.frozen_inputs,'provider_tags')
	OR jsonb_exists(a.frozen_inputs,'audio_upgrade')
	OR COALESCE(a.frozen_inputs #>> '{source_republish,output_root}','')<>''
	OR a.frozen_inputs->>'manual_cover' IS NOT NULL OR a.frozen_inputs->>'manual_lyrics' IS NOT NULL
	OR a.frozen_inputs->>'automatic_lyrics_retry' IS NOT NULL
	OR EXISTS (SELECT 1 FROM matching_local_recheck_publication m
		WHERE m.operation_id=a.operation_id AND m.predecessor_position_id<>m.position_id)
	OR (a.prepared_lyrics IS NULL AND a.frozen_inputs->>'initial_lyrics' IS NOT NULL))`

// RecoverMissingPublicationDeliveries restores an unclaimed delivery only when
// the retained grant determines its route. Prepared candidates and recorded
// native results stay attached to their attempts.
func (repository *SetupManagerRepository) RecoverMissingPublicationDeliveries(ctx context.Context, jobID int64, client RiverInserter) error {
	cursor := uuid.Nil
	const page = 128
	var result error
	for {
		var ids []uuid.UUID
		if err := repository.db.NewRaw(`SELECT o.id FROM operation o
		JOIN track_publication_attempt a ON a.operation_id=o.id
		LEFT JOIN river_job j ON j.id=o.river_job_id
		WHERE o.kind='publish_track_v1' AND o.state='queued' AND a.phase='queued'
			AND o.river_job_id IS NOT NULL AND (?=0 OR o.river_job_id=?) AND o.id>? AND j.id IS NULL
			AND `+missingPublicationDeliveryRoute+`
			AND NOT EXISTS (SELECT 1 FROM publication_execution_claim claim WHERE claim.operation_id=o.id)
		ORDER BY o.id LIMIT ?`, jobID, jobID, cursor, page).Scan(ctx, &ids); err != nil {
			return errors.Join(result, fmt.Errorf("find missing publication deliveries: %w", err))
		}
		for _, id := range ids {
			result = errors.Join(result, repository.recoverMissingPublicationDelivery(ctx, id, jobID, client))
		}
		if len(ids) < page {
			return result
		}
		cursor = ids[len(ids)-1]
	}
}

func (repository *SetupManagerRepository) recoverMissingPublicationDelivery(ctx context.Context, id uuid.UUID, jobID int64, client RiverInserter) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		var epoch, positionID uuid.UUID
		err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR SHARE`).Scan(ctx, &epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		err = tx.NewRaw(`SELECT p.id FROM release_track p JOIN track_publication_attempt a ON a.position_id=p.id
			WHERE a.operation_id=? FOR UPDATE OF p`, id).Scan(ctx, &positionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		attempt := new(TrackPublicationAttempt)
		if err := tx.NewSelect().Model(attempt).Where("operation_id=?", id).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if attempt.PositionID != positionID {
			return nil
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if operation.RiverJobID == nil || (jobID != 0 && *operation.RiverJobID != jobID) {
			return nil
		}
		_, err = restoreMissingPublicationDeliveryTx(ctx, tx, client, epoch, operation, attempt)
		return err
	})
}

// The caller holds the admission gate and locks the epoch, position, attempt,
// and operation in publication order. A restore error must roll back this
// owner's settlement; it says nothing about other terminal owners.
func restoreMissingPublicationDeliveryTx(ctx context.Context, tx bun.Tx, client RiverInserter, epoch uuid.UUID,
	operation *Operation, attempt *TrackPublicationAttempt,
) (bool, error) {
	if client == nil || operation.Kind != "publish_track_v1" || operation.State != "queued" || operation.RiverJobID == nil ||
		attempt.Phase != "queued" || attempt.Epoch != epoch ||
		attempt.PreparedCandidate != nil && !publicationAttemptReadyForTrackDelivery(attempt) {
		return false, nil
	}
	id := operation.ID
	var routable bool
	if err := tx.NewRaw(`SELECT `+missingPublicationDeliveryRoute+`
		AND NOT EXISTS (SELECT 1 FROM river_job WHERE id=?)
		AND NOT EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id=a.operation_id)
		AND NOT EXISTS (SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=a.operation_id)
		AND NOT EXISTS (SELECT 1 FROM publication_ordinary_install_permit WHERE operation_id=a.operation_id)
		FROM track_publication_attempt a WHERE a.operation_id=?`, *operation.RiverJobID, id).Scan(ctx, &routable); err != nil {
		return false, err
	}
	if !routable {
		return false, nil
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return false, err
	}
	hold := new(PublicationSourceHold)
	holdErr := tx.NewSelect().Model(hold).Where("operation_id=?", id).For("UPDATE").Scan(ctx)
	if holdErr != nil && !errors.Is(holdErr, sql.ErrNoRows) {
		return false, holdErr
	}
	if (input.Audio != nil) != (holdErr == nil) || holdErr == nil &&
		(hold.ApplicationAttempt != operation.Attempt || hold.RiverJobID != *operation.RiverJobID ||
			hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(*hold, *input.Audio)) {
		return false, nil // No usable admission authority; ordinary recovery settles it.
	}
	var newJobID int64
	if attempt.CurrentFirstScope != nil || input.AutomaticLyricsRetry != nil || publicationAttemptReadyForTrackDelivery(attempt) {
		newJobID, err = insertMissingPublicationDelivery(ctx, tx, client, attempt)
		if err != nil {
			return false, err
		}
	} else {
		job, err := client.InsertTx(ctx, tx.Tx, publication.AssetsArgs{OperationID: id}, nil)
		if err != nil {
			return false, fmt.Errorf("redeliver publication assets: %w", err)
		}
		if job == nil || job.Job == nil || job.Job.ID <= 0 {
			return false, errors.New("redeliver publication assets: missing job identity")
		}
		newJobID = job.Job.ID
	}
	if holdErr == nil {
		if _, err := tx.ExecContext(ctx, releasePublicationHoldSQL, id); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET river_job_id=?,updated_at=now() WHERE id=?`), newJobID, id); err != nil {
		return false, err
	}
	if holdErr == nil {
		hold.RiverJobID = newJobID
		if _, err := tx.NewInsert().Model(hold).Exec(ctx); err != nil {
			return false, err
		}
	}
	if err := validatePublicationOperationOwnership(ctx, tx, id); err != nil {
		return false, err
	}
	return true, nil
}
