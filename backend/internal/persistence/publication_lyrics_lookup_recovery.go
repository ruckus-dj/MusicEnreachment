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

// RecoverPublicationLyricsLookups replaces missing preview jobs but does not
// give an exhausted explicit lookup another retry budget without confirmation.
// operation_id is retained; the old delivery loses its authority atomically.
func (repository *SetupManagerRepository) RecoverPublicationLyricsLookups(ctx context.Context, jobID int64, client RiverInserter) error {
	cursor := uuid.Nil
	const page = 128
	var result error
	if jobID == 0 {
		result = cleanupMetadataLyrics(ctx, repository.db)
	}
	for {
		var ids []uuid.UUID
		if err := repository.db.NewRaw(`SELECT o.id FROM operation o
		JOIN publication_lyrics_lookup l ON l.operation_id=o.id
		LEFT JOIN river_job j ON j.id=o.river_job_id
		WHERE o.kind=? AND o.state IN ('queued','running') AND l.state IN ('queued','running')
		AND (?=0 OR o.river_job_id=?) AND o.id>?
		AND (j.id IS NULL OR j.state IN ('completed','cancelled','discarded')
			OR j.kind<>? OR j.queue<>? OR j.args->>'operation_id' IS DISTINCT FROM o.id::text)
		ORDER BY o.id LIMIT ?`,
			publication.LyricsPreparationOperationKind, jobID, jobID, cursor, publication.LyricsPreparationOperationKind, publication.AssetsQueue, page).Scan(ctx, &ids); err != nil {
			return errors.Join(result, fmt.Errorf("find unresolved publication lyrics previews: %w", err))
		}
		for _, id := range ids {
			result = errors.Join(result, repository.recoverPublicationLyricsLookup(ctx, id, jobID, client))
		}
		if len(ids) < page {
			return result
		}
		cursor = ids[len(ids)-1]
	}
}

func (repository *SetupManagerRepository) recoverPublicationLyricsLookup(ctx context.Context, id uuid.UUID, jobID int64, client RiverInserter) error {
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var operationState string
		var attempt int
		var previousJobID *int64
		err := tx.NewRaw(`SELECT o.state,o.attempt,o.river_job_id FROM operation o
			JOIN publication_lyrics_lookup l ON l.operation_id=o.id
			WHERE o.id=? AND o.kind=? AND o.state IN ('queued','running') AND l.state IN ('queued','running')
			AND (?=0 OR o.river_job_id=?)`, id, publication.LyricsPreparationOperationKind, jobID, jobID).
			Scan(ctx, &operationState, &attempt, &previousJobID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("observe publication lyrics recovery: %w", err)
		}
		job, err := readPublicationLyricsJob(ctx, tx, id, previousJobID)
		if err != nil {
			return err
		}
		writeOperation := func(set string, args ...any) error {
			args = append(args, id, publication.LyricsPreparationOperationKind, operationState, attempt, previousJobID)
			updated, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET `+set+`
				WHERE id=? AND kind=? AND state=? AND attempt=? AND river_job_id IS NOT DISTINCT FROM ?`), args...)
			return checkPublicationLyricsLookupWrite("recover operation", updated, err)
		}
		switch job.state {
		case "completed", "cancelled", "discarded":
			const safe = "lyrics_lookup_delivery_ended"
			failure, err := repository.lyricsFailure(ctx, tx, id, safe)
			if err != nil {
				return err
			}
			if err := writeOperation(`state='failed',stage='lyrics_preparation_failed',safe_error=?,finished_at=now(),updated_at=now()`, safe); err != nil {
				return err
			}
			if err := failure.apply(ctx, tx, id); err != nil {
				return err
			}
			return job.writeMilestone(ctx, tx, id, *previousJobID, safe)
		case "":
			replacement, err := client.InsertTx(ctx, tx.Tx, publication.LyricsPreparationArgs{OperationID: id}, nil)
			if err != nil {
				return fmt.Errorf("redeliver publication lyrics preview: %w", err)
			}
			if replacement == nil || replacement.Job == nil || replacement.Job.ID <= 0 {
				return errors.New("redeliver publication lyrics preview: missing job identity")
			}
			if err := writeOperation(`state='queued',stage='queued',river_job_id=?,attempt=attempt+1,
				started_at=NULL,updated_at=now()`, replacement.Job.ID); err != nil {
				return err
			}
			updated, err := tx.ExecContext(ctx, `UPDATE publication_lyrics_lookup SET state='queued',updated_at=now()
				WHERE operation_id=? AND state IN ('queued','running')`, id)
			if err := checkPublicationLyricsLookupWrite("requeue intent", updated, err); err != nil {
				return err
			}
			// A mismatched job is not ours to mutate. Recheck its route in
			// a fresh snapshot after the guarded writes, which may have waited.
			previous, err := readPublicationLyricsJob(ctx, tx, id, previousJobID)
			if err != nil {
				return err
			}
			if previous.state != "" {
				return errPublicationLyricsLookupChanged
			}
			return nil
		default:
			return nil
		}
	})
	if errors.Is(err, errPublicationLyricsLookupChanged) {
		return nil
	}
	return err
}
