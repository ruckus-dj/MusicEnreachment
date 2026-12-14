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
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		snapshot, err := readMissingPublicationDelivery(ctx, tx, id)
		if err != nil {
			return err
		}
		if snapshot == nil || snapshot.operation.RiverJobID == nil ||
			jobID != 0 && *snapshot.operation.RiverJobID != jobID {
			return nil
		}
		_, err = snapshot.restore(ctx, tx, client)
		return err
	})
	if errors.Is(err, errPublicationDeliveryChanged) {
		return nil
	}
	return err
}

// A restore error must roll back this owner's settlement; it says nothing
// about other terminal owners.
func restoreMissingPublicationDeliveryTx(ctx context.Context, tx bun.Tx, client RiverInserter, epoch uuid.UUID,
	operation *Operation, attempt *TrackPublicationAttempt,
) (bool, error) {
	snapshot, err := readMissingPublicationDelivery(ctx, tx, operation.ID)
	if err != nil || snapshot == nil {
		return false, err
	}
	if snapshot.attempt.Epoch != epoch || snapshot.attempt.PositionID != attempt.PositionID ||
		snapshot.attempt.CandidateGeneration != attempt.CandidateGeneration ||
		snapshot.operation.Attempt != operation.Attempt || !sameOptionalInt64(snapshot.operation.RiverJobID, operation.RiverJobID) {
		return false, errPublicationDeliveryChanged
	}
	return snapshot.restore(ctx, tx, client)
}

type missingPublicationDeliverySnapshot struct {
	operation                Operation
	attempt                  TrackPublicationAttempt
	operationRow, attemptRow string
}

func readMissingPublicationDelivery(ctx context.Context, tx bun.Tx, id uuid.UUID) (*missingPublicationDeliverySnapshot, error) {
	var operation struct {
		Operation
		Witness string
	}
	var attempt struct {
		TrackPublicationAttempt
		Witness string
	}
	for _, read := range []struct {
		query string
		dest  any
	}{
		{`SELECT o.*,to_jsonb(o)::text AS witness FROM operation o WHERE o.id=?`, &operation},
		{`SELECT a.*,to_jsonb(a)::text AS witness FROM track_publication_attempt a WHERE a.operation_id=?`, &attempt},
	} {
		if err := tx.NewRaw(read.query, id).Scan(ctx, read.dest); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return nil, err
		}
	}
	return &missingPublicationDeliverySnapshot{
		operation: operation.Operation, operationRow: operation.Witness,
		attempt: attempt.TrackPublicationAttempt, attemptRow: attempt.Witness,
	}, nil
}

const missingPublicationDeliveryScope = `EXISTS (SELECT 1 FROM track_publication_attempt a
	JOIN release_track p ON p.id=a.position_id
	JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=a.epoch
	WHERE a.operation_id=? AND to_jsonb(a)=?::jsonb AND ` + missingPublicationDeliveryRoute + `
	AND NOT EXISTS (SELECT 1 FROM output_reset_journal WHERE state<>'finished')
	AND NOT EXISTS (SELECT 1 FROM river_job WHERE id=?)
	AND NOT EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id=a.operation_id)
	AND NOT EXISTS (SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=a.operation_id)
	AND NOT EXISTS (SELECT 1 FROM publication_ordinary_install_permit WHERE operation_id=a.operation_id))`

func (snapshot *missingPublicationDeliverySnapshot) restore(ctx context.Context, tx bun.Tx, client RiverInserter) (bool, error) {
	operation, attempt := &snapshot.operation, &snapshot.attempt
	if client == nil || operation.Kind != "publish_track_v1" || operation.State != "queued" || operation.RiverJobID == nil ||
		attempt.Phase != "queued" ||
		attempt.PreparedCandidate != nil && !publicationAttemptReadyForTrackDelivery(attempt) {
		return false, nil
	}
	id := operation.ID
	scope := []any{id, snapshot.attemptRow, *operation.RiverJobID}
	var routable bool
	if err := tx.NewRaw(`SELECT `+missingPublicationDeliveryScope, scope...).Scan(ctx, &routable); err != nil {
		return false, err
	}
	if !routable {
		return false, nil
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return false, err
	}
	var observedHold struct {
		PublicationSourceHold
		Witness string
	}
	hold := &observedHold.PublicationSourceHold
	holdErr := tx.NewRaw(`SELECT h.operation_id,h.application_attempt,h.river_job_id,h.epoch,h.hold_uuid,
		h.source_root_id,h.source_location_id,h.work_id,h.media_variant_id,h.configured_path,h.inventory_path,
		h.relative_path,h.size_bytes,h.mtime,h.receipt_track_source_id,h.receipt_track_id,to_jsonb(h)::text AS witness
		FROM publication_source_hold h WHERE h.operation_id=?`, id).Scan(ctx, &observedHold)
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
		result, err := tx.ExecContext(ctx, `DELETE FROM publication_source_hold h
			WHERE operation_id=? AND to_jsonb(h)=?::jsonb`+holdReleaseWakeSQL, id, observedHold.Witness)
		if err != nil {
			return false, err
		}
		if err := checkPublicationRecoveryMutation(result, 1, "release old publication source hold"); err != nil {
			return false, err
		}
	}
	result, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET river_job_id=?,updated_at=now()
		WHERE id=? AND to_jsonb(operation)=?::jsonb
		AND NOT EXISTS (SELECT 1 FROM publication_source_hold WHERE operation_id=operation.id)
		AND `+missingPublicationDeliveryScope), append([]any{newJobID, id, snapshot.operationRow}, scope...)...)
	if err != nil {
		return false, err
	}
	if err := checkPublicationRecoveryMutation(result, 1, "rebind missing publication delivery"); err != nil {
		return false, err
	}
	if holdErr == nil {
		hold.RiverJobID = newJobID
		result, err := tx.NewInsert().Model(hold).On("CONFLICT DO NOTHING").Exec(ctx)
		if err != nil {
			return false, err
		}
		if err := checkPublicationRecoveryMutation(result, 1, "rebind publication source hold"); err != nil {
			return false, err
		}
	}
	if err := validatePublicationOperationOwnership(ctx, tx, id); err != nil {
		return false, err
	}
	if err := tx.NewRaw(`SELECT `+missingPublicationDeliveryScope, scope...).Scan(ctx, &routable); err != nil {
		return false, err
	}
	if !routable {
		return false, errPublicationDeliveryChanged
	}
	return true, nil
}

func checkPublicationRecoveryMutation(result sql.Result, expected int64, action string) error {
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: count changed rows: %w", action, err)
	}
	if count != expected {
		return fmt.Errorf("%s: changed %d rows, expected %d: %w", action, count, expected, errPublicationDeliveryChanged)
	}
	return nil
}
