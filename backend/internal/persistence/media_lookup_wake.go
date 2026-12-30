package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

type mediaOwner struct {
	table string
	id    string
}

var (
	libraryMedia = mediaOwner{"library_artwork_delivery", "river_job_id"}
	albumMedia   = mediaOwner{"publication_automatic_album_cover_demand", "job_id"}
)

// ResolveMediaLookupTx runs under the operation/attempt fence. Serializing on
// the demand row lets the terminal listener win either side of the ACK race.
func ResolveMediaLookupTx(ctx context.Context, tx bun.Tx, client RiverInserter, operationID uuid.UUID, attempt int, outcome, versionID string) error {
	if operationID == uuid.Nil || attempt < 1 || outcome != "success" && outcome != "failure" {
		return ErrMediaStorage
	}
	for _, owner := range []mediaOwner{libraryMedia, albumMedia} {
		var ids []int64
		if err := tx.NewRaw(`UPDATE `+owner.table+` SET mb_checkpoint=mb_checkpoint ||
			jsonb_build_object('stage','ready','outcome',?::text,'version',?::text)
			WHERE mb_operation_id=? AND mb_attempt=? AND mb_checkpoint->>'stage'='waiting'
			RETURNING `+owner.id, outcome, versionID, operationID, attempt).Scan(ctx, &ids); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := owner.wake(ctx, tx, client, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// wake returns true when ordinary terminal handling must leave this demand
// alone. A missing successor is repaired with its checkpoint and budget.
func (owner mediaOwner) wake(ctx context.Context, tx bun.Tx, client RiverInserter, id int64) (bool, error) {
	var stage string
	var remaining int
	var op uuid.UUID
	var attempt int
	err := tx.NewRaw(`SELECT mb_checkpoint->>'stage',(mb_checkpoint->>'remaining')::int,mb_operation_id,mb_attempt
		FROM `+owner.table+` WHERE `+owner.id+`=? AND mb_checkpoint IS NOT NULL FOR UPDATE`, id).
		Scan(ctx, &stage, &remaining, &op, &attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || stage == "waiting" {
		return true, err
	}
	var state string
	match := `EXISTS (SELECT FROM library_artwork_delivery d WHERE d.river_job_id=j.id AND d.job_kind=j.kind AND d.job_args=j.args)`
	if owner == albumMedia {
		match = `j.kind='automatic_album_first_cover_v1' AND j.queue IN ` + automaticFirstCoverQueuesSQL + `
			AND EXISTS (SELECT FROM publication_automatic_album_cover_demand d
				JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
				WHERE d.job_id=j.id AND d.apply_operation_id::text=j.args->>'apply_operation_id'
				AND d.album_delivery::text=j.args->>'delivery' AND album.release_id::text=j.args->>'release_id'
				AND d.edition_id::text=j.args->>'edition_id' AND d.position_id::text=j.args->>'position_id'
				AND COALESCE(j.args->'fallback','false'::jsonb)='false'::jsonb)`
	}
	err = tx.NewRaw(`SELECT state FROM river_job j WHERE j.id=? AND `+match+` FOR UPDATE OF j`, id).Scan(ctx, &state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}
	if state != "" && state != "discarded" && state != "cancelled" && state != "completed" {
		return true, nil
	}
	var args river.JobArgs
	var opts *river.InsertOpts
	if owner == albumMedia {
		if stage == "resume" && state != "" {
			return false, nil // Existing terminal policy owns a spent live budget.
		}
		var a AutomaticAlbumFirstCoverArgs
		err := tx.NewRaw(`SELECT d.apply_operation_id,d.album_delivery,album.release_id,d.edition_id,d.position_id
			FROM publication_automatic_album_cover_demand d JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
			WHERE d.job_id=? AND NOT d.exhausted AND NOT d.fallback AND `+automaticAlbumDispatchPositionAvailableSQL, id).
			Scan(ctx, &a.ApplyOperationID, &a.Delivery, &a.ReleaseID, &a.EditionID, &a.PositionID)
		if errors.Is(err, sql.ErrNoRows) {
			return true, owner.retire(ctx, tx, id, op, attempt)
		}
		if err != nil {
			return true, err
		}
		args, opts = a, &river.InsertOpts{Queue: LibraryFirstCoversQueue, Priority: 1}
	} else {
		var kind string
		var raw []byte
		var priority int
		var owed, renew bool
		err := tx.NewRaw(`SELECT job_kind,job_args,priority,renew_on_failure,continuation_owed AND
			committed_attempted_at IS NOT DISTINCT FROM (SELECT attempted_at FROM river_job WHERE id=?)
			FROM library_artwork_delivery WHERE river_job_id=?`, id, id).Scan(ctx, &kind, &raw, &priority, &renew, &owed)
		if err != nil {
			return true, err
		}
		if stage == "done" || stage == "resume" && state != "" && !owed {
			if renew && (state == "discarded" || state == "cancelled") {
				if _, err := tx.ExecContext(ctx, `UPDATE library_artwork_delivery SET mb_operation_id=NULL,mb_attempt=NULL,mb_checkpoint=NULL
					WHERE river_job_id=?`, id); err != nil {
					return true, err
				}
				return false, CleanupMediaLookupTx(ctx, tx, op, attempt)
			}
			if err := owner.retire(ctx, tx, id, op, attempt); err != nil {
				return true, err
			}
			return true, nil
		}
		switch kind {
		case (LibraryArtistPhotoArgs{}).Kind():
			var a LibraryArtistPhotoArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return true, err
			}
			args, opts = a, LibraryArtistPhotoInsertOpts()
			opts.Priority = priority
		case (LibraryEditionArtworkArgs{}).Kind():
			var a LibraryEditionArtworkArgs
			if err := json.Unmarshal(raw, &a); err != nil {
				return true, err
			}
			args, opts = a, ReleaseArtworkInsertOpts(priority)
		default:
			return true, ErrMediaStorage
		}
	}
	opts.MaxAttempts = remaining
	opts.Metadata = []byte(`{"media_handoff":true}`)
	insert, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return true, err
	}
	if insert == nil || insert.Job == nil || insert.Job.ID <= 0 || insert.Job.ID == id || insert.UniqueSkippedAsDuplicate {
		return true, ErrMediaStorage
	}
	extra := ""
	if owner == libraryMedia {
		extra = ",selected_image_id=NULL,selected_attempted_at=NULL,committed_attempted_at=NULL"
	}
	result, err := tx.ExecContext(ctx, `UPDATE `+owner.table+` SET `+owner.id+`=?,
		mb_checkpoint=mb_checkpoint || '{"stage":"resume"}'::jsonb`+extra+`
		WHERE `+owner.id+`=? AND mb_operation_id=? AND mb_attempt=? AND mb_checkpoint->>'stage'=?`,
		insert.Job.ID, id, op, attempt, stage)
	if err != nil {
		return true, err
	}
	return true, requireRowsAffected(result, 1, "transfer media delivery")
}

func (owner mediaOwner) retire(ctx context.Context, tx bun.Tx, id int64, op uuid.UUID, attempt int) error {
	query := `DELETE FROM library_artwork_delivery WHERE river_job_id=?`
	if owner == albumMedia {
		query = `DELETE FROM publication_automatic_album_cover_demand WHERE job_id=?`
	}
	if _, err := tx.ExecContext(ctx, query+` AND mb_operation_id=? AND mb_attempt=?`, id, op, attempt); err != nil {
		return err
	}
	return CleanupMediaLookupTx(ctx, tx, op, attempt)
}

// Keep the old physical ID until the terminal listener observes the ACK.
// A crash after this commit is an ACK-only redelivery, even after pruning.
func FinishMediaDelivery(ctx context.Context) error {
	d := mediaFrom(ctx)
	if d == nil || d.album || d.check.Stage != "resume" {
		return nil
	}
	j := d.job
	return d.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE library_artwork_delivery d SET mb_checkpoint=mb_checkpoint || '{"stage":"done"}'::jsonb
		FROM river_job j WHERE d.river_job_id=j.id AND j.id=? AND j.attempt=? AND j.attempted_at=? AND j.state='running'
		AND d.mb_operation_id=? AND d.mb_attempt=? AND d.mb_checkpoint->>'stage'='resume'`,
			j.ID, j.Attempt, j.AttemptedAt, d.op, d.attempt)
		if err != nil {
			return err
		}
		if err := requireRowsAffected(result, 1, "finish media execution"); err != nil {
			return err
		}
		return CleanupMediaLookupTx(ctx, tx, d.op, d.attempt)
	})
}

// Coalesce admissions with a detached demand even after its River row has
// disappeared. Holding the demand lock also serializes priority promotion.
func joinMediaDemand(ctx context.Context, tx bun.Tx, args river.JobArgs, priority int) (bool, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE library_artwork_delivery SET priority=LEAST(priority,NULLIF(?,0))
		WHERE job_kind=? AND job_args=?::jsonb AND mb_checkpoint IS NOT NULL
		AND (mb_checkpoint->>'stage' IN ('waiting','ready') OR
			(mb_checkpoint->>'stage'='resume' AND (NOT EXISTS (SELECT 1 FROM river_job WHERE id=river_job_id)
				OR continuation_owed AND EXISTS (SELECT 1 FROM river_job WHERE id=river_job_id
					AND state IN ('cancelled','completed','discarded')
					AND attempted_at IS NOT DISTINCT FROM committed_attempted_at))))`,
		priority, args.Kind(), string(raw))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}
