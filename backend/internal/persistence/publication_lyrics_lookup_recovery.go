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
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		operation, err := repository.GetOperationForUpdate(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if operation.Kind != publication.LyricsPreparationOperationKind || operation.State != "queued" && operation.State != "running" {
			return nil
		}
		if jobID != 0 && (operation.RiverJobID == nil || *operation.RiverJobID != jobID) {
			return nil
		}
		var state string
		if operation.RiverJobID != nil {
			err = tx.NewRaw(`SELECT state FROM river_job WHERE id=? AND kind=? AND queue=? AND args->>'operation_id'=? FOR UPDATE`,
				*operation.RiverJobID, publication.LyricsPreparationOperationKind, publication.AssetsQueue, id.String()).Scan(ctx, &state)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		lookup := new(PublicationLyricsLookup)
		if err := tx.NewSelect().Model(lookup).Where("operation_id=? AND state IN ('queued','running')", id).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		switch state {
		case "completed", "cancelled", "discarded":
			const safe = "lyrics_lookup_delivery_ended"
			if _, err := tx.ExecContext(ctx, `UPDATE publication_lyrics_lookup SET state='failed',warning_code=?,safe_error=?,updated_at=now() WHERE id=?`, safe, safe, lookup.ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state='failed',stage='lyrics_preparation_failed',safe_error=?,finished_at=now(),updated_at=now() WHERE id=?`), safe, id)
			return err
		case "":
			job, err := client.InsertTx(ctx, tx.Tx, publication.LyricsPreparationArgs{OperationID: id}, nil)
			if err != nil {
				return fmt.Errorf("redeliver publication lyrics preview: %w", err)
			}
			if job == nil || job.Job == nil || job.Job.ID <= 0 {
				return errors.New("redeliver publication lyrics preview: missing job identity")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE publication_lyrics_lookup SET state='queued',updated_at=now() WHERE id=?`, lookup.ID); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state='queued',stage='queued',river_job_id=?,attempt=attempt+1,
					started_at=NULL,updated_at=now() WHERE id=?`), job.Job.ID, id)
			return err
		default:
			return nil
		}
	})
}
