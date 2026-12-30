package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

func rememberLibraryArtworkDelivery(ctx context.Context, tx bun.Tx, args river.JobArgs, priority int, result *rivertype.JobInsertResult) error {
	if result == nil || result.Job == nil || result.Job.ID < 1 {
		return errors.New("remember library artwork delivery: missing River identity")
	}
	switch result.Job.State {
	case rivertype.JobStateCompleted, rivertype.JobStateCancelled, rivertype.JobStateDiscarded:
		return nil
	}
	payload, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("encode library artwork demand: %w", err)
	}
	if priority == 0 {
		priority = result.Job.Priority
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO library_artwork_delivery(river_job_id,job_kind,job_args,priority,renew_on_failure)
		VALUES (?,?,?::jsonb,?,?) ON CONFLICT (river_job_id)
		DO UPDATE SET priority=LEAST(library_artwork_delivery.priority,EXCLUDED.priority),
			renew_on_failure=library_artwork_delivery.renew_on_failure OR EXCLUDED.renew_on_failure`,
		result.Job.ID, args.Kind(), string(payload), priority, duplicatesFinalProviderAttempt(result)); err != nil {
		return fmt.Errorf("remember library artwork delivery: %w", err)
	}
	return nil
}

// RecoverLibraryArtworkDeliveries uses only known admissions, not a catalog
// sweep. A missing job is redelivered; a terminal job has spent its budget
// unless that execution committed an owed handoff or a newer request joined
// during its already-running final attempt.
func (repository *LibraryRepository) RecoverLibraryArtworkDeliveries(ctx context.Context, jobID int64, client RiverInserter) error {
	const page = 128
	var cursor int64
	for {
		var ids []int64
		if err := repository.db.NewRaw(`SELECT d.river_job_id FROM library_artwork_delivery d
			LEFT JOIN river_job j ON j.id=d.river_job_id
			WHERE d.river_job_id>? AND (?=0 OR d.river_job_id=?)
				AND (j.id IS NULL OR j.state IN ('cancelled','completed','discarded'))
			ORDER BY d.river_job_id LIMIT ?`, cursor, jobID, jobID, page).Scan(ctx, &ids); err != nil {
			return fmt.Errorf("find unresolved library artwork deliveries: %w", err)
		}
		for _, id := range ids {
			if err := repository.recoverLibraryArtworkDelivery(ctx, id, client); err != nil {
				return fmt.Errorf("recover library artwork delivery %d: %w", id, err)
			}
		}
		if len(ids) < page {
			return nil
		}
		cursor = ids[len(ids)-1]
	}
}

func (repository *LibraryRepository) recoverLibraryArtworkDelivery(ctx context.Context, id int64, client RiverInserter) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var edition string
		err := tx.NewRaw(`SELECT COALESCE(job_args->>'release_mbid', '') FROM library_artwork_delivery
			WHERE river_job_id=? AND job_kind='library_edition_artwork_v1'
				AND COALESCE(job_args->>'front_only', 'false')='false'`, id).Scan(ctx, &edition)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if edition != "" {
			if err := lockReleaseArtworkEdition(ctx, tx, edition); err != nil {
				return err
			}
		}
		if handled, err := libraryMedia.wake(ctx, tx, client, id); err != nil || handled {
			return err
		}
		var kind string
		var payload json.RawMessage
		var priority int
		var renew, owed bool
		var committed *time.Time
		if err := tx.NewRaw(`SELECT job_kind,job_args,priority,renew_on_failure,continuation_owed,committed_attempted_at
			FROM library_artwork_delivery WHERE river_job_id=? FOR UPDATE`, id).
			Scan(ctx, &kind, &payload, &priority, &renew, &owed, &committed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		var state string
		var attempted *time.Time
		query := `SELECT state,attempted_at FROM river_job WHERE id=?`
		if edition != "" {
			// Recovery and execution coordinate on the edition. Concurrent
			// admission instead compares the exact continuation it consumes.
			query += ` FOR UPDATE`
		}
		err = tx.NewRaw(query, id).Scan(ctx, &state, &attempted)
		terminal := state == "cancelled" || state == "completed" || state == "discarded"
		handoff := owed && ((committed == nil && attempted == nil) || (committed != nil && attempted != nil && committed.Equal(*attempted)))
		switch {
		case errors.Is(err, sql.ErrNoRows), err == nil && (terminal && handoff || renew && (state == "cancelled" || state == "discarded")):
			switch kind {
			case (LibraryArtistPhotoArgs{}).Kind():
				var args LibraryArtistPhotoArgs
				if err := json.Unmarshal(payload, &args); err != nil {
					return err
				}
				if err := insertLibraryArtistPhotoJobTx(ctx, tx, client, args); err != nil {
					return err
				}
			case (LibraryEditionArtworkArgs{}).Kind():
				var args LibraryEditionArtworkArgs
				if err := json.Unmarshal(payload, &args); err != nil {
					return err
				}
				if _, err := insertReleaseArtworkJobTx(ctx, tx, client, args, ReleaseArtworkInsertOpts(priority)); err != nil {
					return err
				}
			default:
				return errors.New("unsupported library artwork action")
			}
		case err != nil:
			return err
		case !terminal:
			return nil
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM library_artwork_delivery WHERE river_job_id=?`, id)
		return err
	})
}
