package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// Ownership is independent of demand: changing an attempt must not take
// the request row that a concurrent producer needs to leave the next turn.
const advanceReleasedOwnersSQL = `INSERT INTO publication_owner_revision AS r(position_id,revision)
	SELECT DISTINCT position_id,1 FROM released ORDER BY position_id
	ON CONFLICT (position_id) DO UPDATE SET revision=r.revision+1`

// Compare the destination settings (including absent keys) and cover receipt
// in the slot write. Catalog projections instead leave independent demand.
const audioPlanningWitnessSQL = `jsonb_build_array(
	(SELECT jsonb_object_agg(setting_name,setting_value) FROM app_setting
		WHERE setting_name IN (?) AND setting_name NOT IN ('media_provider_policy','lrclib_enabled')),
	COALESCE((SELECT setting_value::jsonb->>'lyrics_mode' FROM app_setting WHERE setting_name='media_provider_policy'),'` + domain.DefaultLyricsMode + `'),
	COALESCE((SELECT setting_value::boolean FROM app_setting WHERE setting_name='lrclib_enabled'),true),
	(SELECT jsonb_build_array(revision,mode,selected_generation,selected_mime,selected_sha256,selected_size,
		pending_generation,acquisition_owner) FROM release_publication_cover WHERE release_id=?))`

var ErrPublicationSlotClaimLost = fmt.Errorf("publication slot witness changed: %w", ErrPublicationAdmissionConflict)

func claimPublicationSlot(ctx context.Context, tx bun.Tx, position, release, track uuid.UUID, observed int64, witness string) error {
	var result sql.Result
	var err error
	args := []any{position, release, track}
	condition := ""
	if witness != "" {
		condition = ` AND ` + audioPlanningWitnessSQL + `=?::jsonb`
		args = append(args, bun.List(publicationPlanningKeys), release, witness)
	}
	if observed == 0 {
		result, err = tx.ExecContext(ctx, `INSERT INTO publication_owner_revision(position_id,revision)
			SELECT id,1 FROM release_track WHERE id=? AND release_id=? AND track_id=?`+condition+`
			ON CONFLICT (position_id) DO NOTHING`, args...)
	} else {
		result, err = tx.ExecContext(ctx, `UPDATE publication_owner_revision r SET revision=r.revision+1
			FROM release_track p WHERE r.position_id=p.id AND p.id=? AND p.release_id=? AND p.track_id=?`+condition+`
			AND r.revision=?`, append(args, observed)...)
	}
	if err != nil {
		return fmt.Errorf("claim publication slot: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("claim publication slot: count claimed rows: %w", err)
	} else if n != 1 {
		return ErrPublicationSlotClaimLost
	}
	return nil
}

// A cross-position move owns both slots until its membership is settled.
// Claim them in position order so competing moves use the same write order.
func claimAdmissionSlots(ctx context.Context, tx bun.Tx, request PublicationAdmission, release, track uuid.UUID, revision int64) error {
	destination := request.PositionID
	predecessor := request.namespacePredecessor
	if predecessor == nil {
		predecessor = request.namespaceAdoption
	}
	if predecessor == nil || predecessor.PredecessorPositionID == destination {
		return claimPublicationSlot(ctx, tx, destination, release, track, revision, request.planningWitness)
	}
	previous := predecessor.PredecessorPositionID
	var oldRelease, oldTrack uuid.UUID
	var oldRevision int64
	err := tx.NewRaw(`SELECT p.release_id,p.track_id,COALESCE(r.revision,0)
		FROM release_track p JOIN track_publication c ON c.position_id=p.id
		LEFT JOIN publication_owner_revision r ON r.position_id=p.id
		WHERE p.id=? AND c.epoch=? AND c.generation=?
		AND NOT EXISTS (SELECT FROM track_publication_attempt a WHERE a.position_id=p.id)`,
		previous, request.ExpectedEpoch, predecessor.PredecessorGeneration).Scan(ctx, &oldRelease, &oldTrack, &oldRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return fmt.Errorf("observe predecessor slot: %w", err)
	}
	used, err := matchingRecheckPublicationUsesPosition(ctx, tx, request.ExpectedEpoch, previous)
	if err != nil || used {
		return errors.Join(err, ErrPublicationAdmissionConflict)
	}
	if previous.String() < destination.String() {
		if err := claimPublicationSlot(ctx, tx, previous, oldRelease, oldTrack, oldRevision, ""); err != nil {
			return err
		}
		return claimPublicationSlot(ctx, tx, destination, release, track, revision, request.planningWitness)
	}
	if err := claimPublicationSlot(ctx, tx, destination, release, track, revision, request.planningWitness); err != nil {
		return err
	}
	return claimPublicationSlot(ctx, tx, previous, oldRelease, oldTrack, oldRevision, "")
}

func advancePublicationOwner(ctx context.Context, tx bun.Tx, position uuid.UUID) error {
	result, err := tx.NewRaw(`INSERT INTO publication_owner_revision AS r(position_id,revision)
		VALUES (?,1) ON CONFLICT (position_id) DO UPDATE SET revision=r.revision+1`, position).Exec(ctx)
	if err != nil {
		return fmt.Errorf("advance publication owner: %w", err)
	}
	return requireRowsAffected(result, 1, "advance publication owner")
}

func advanceManualPosition(ctx context.Context, tx bun.Tx, position uuid.UUID) error {
	result, err := tx.NewRaw(`INSERT INTO manual_track_revision AS r(track_id)
		SELECT track_id FROM release_track WHERE id=?
		ON CONFLICT (track_id) DO UPDATE SET revision=r.revision+1`, position).Exec(ctx)
	if err != nil {
		return fmt.Errorf("advance manual position: %w", err)
	}
	return requireRowsAffected(result, 1, "advance manual position")
}

func advancePublicationCurrent(ctx context.Context, tx bun.Tx, position uuid.UUID) error {
	if err := advancePublicationOwner(ctx, tx, position); err != nil {
		return err
	}
	if err := advanceManualPosition(ctx, tx, position); err != nil {
		return err
	}
	return notifyLibraryTargetQuery(ctx, tx, true, false, `SELECT 'release'::text,release_id FROM release_track WHERE id=?`, position)
}
