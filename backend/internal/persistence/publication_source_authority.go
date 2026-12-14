package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// compareAndSetPositionSourceAuthorityTx binds one authority revision to the
// publication generation. A nil expected revision means authority is unknown.
func compareAndSetPositionSourceAuthorityTx(ctx context.Context, tx bun.Tx, expectedRevision *uuid.UUID, authority PositionSourceAuthority) (bool, error) {
	if authority.PositionID == uuid.Nil || authority.Revision == uuid.Nil || authority.PublicationGeneration == uuid.Nil || authority.PublicationEpoch == uuid.Nil || authority.SourceLocationID == uuid.Nil || authority.MediaVariantID == uuid.Nil || (authority.Mode != "manual" && authority.Mode != "automatic") {
		return false, fmt.Errorf("compare position source authority: invalid authority")
	}
	now := time.Now().UTC()
	var result sql.Result
	var err error
	if expectedRevision == nil {
		result, err = tx.NewRaw(`INSERT INTO position_source_authority(position_id,mode,revision,publication_epoch,publication_generation,source_location_id,media_variant_id,updated_at)
			SELECT p.position_id,?,?::uuid,p.epoch,p.generation,?::uuid,?::uuid,?::timestamptz FROM track_publication p
			WHERE p.position_id=? AND p.epoch=? AND p.generation=?
			ON CONFLICT (position_id) DO NOTHING`, authority.Mode, authority.Revision, authority.SourceLocationID, authority.MediaVariantID, now,
			authority.PositionID, authority.PublicationEpoch, authority.PublicationGeneration).Exec(ctx)
	} else {
		result, err = tx.NewRaw(`UPDATE position_source_authority AS a
			SET mode=?,revision=?,publication_epoch=p.epoch,publication_generation=p.generation,source_location_id=?,media_variant_id=?,updated_at=?
			FROM track_publication p
			WHERE a.position_id=p.position_id AND a.revision=? AND p.position_id=? AND p.epoch=? AND p.generation=?`,
			authority.Mode, authority.Revision, authority.SourceLocationID, authority.MediaVariantID, now, *expectedRevision,
			authority.PositionID, authority.PublicationEpoch, authority.PublicationGeneration).Exec(ctx)
	}
	if err != nil {
		return false, fmt.Errorf("compare position source authority: %w", err)
	}
	return checkPositionSourceAuthorityWrite(ctx, tx, result, authority.PositionID, authority.PublicationEpoch, authority.PublicationGeneration)
}

func checkPositionSourceAuthorityWrite(ctx context.Context, tx bun.Tx, result sql.Result, position, epoch, generation uuid.UUID) (bool, error) {
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count position source authority write: %w", err)
	}
	if rows > 1 {
		return false, fmt.Errorf("write position source authority: expected at most one row, got %d", rows)
	}
	if rows == 1 {
		if err := advanceManualPosition(ctx, tx, position); err != nil {
			return false, err
		}
	}
	// Settlement already owns its CURRENT write. Check the generation again
	// after any wait on the authority or manual revision writes.
	var current bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND epoch=? AND generation=?)`,
		position, epoch, generation).Scan(ctx, &current); err != nil {
		return false, fmt.Errorf("check position source authority CURRENT: %w", err)
	}
	if !current {
		return false, fmt.Errorf("compare position source authority: current publication changed: %w", ErrPublicationAdmissionConflict)
	}
	return rows == 1, nil
}

// carryPositionSourceAuthorityTx advances only an existing, generation-matched
// current authority record. Missing legacy evidence remains unknown.
func carryPositionSourceAuthorityTx(ctx context.Context, tx bun.Tx, previous, next TrackPublication) error {
	if previous.PositionID != next.PositionID {
		return fmt.Errorf("carry position source authority: current position changed: %w", ErrPublicationAdmissionConflict)
	}
	var authority PositionSourceAuthority
	err := tx.NewSelect().Model(&authority).Where("position_id = ?", previous.PositionID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("carry position source authority: read current authority: %w", err)
	}
	if authority.PublicationEpoch != previous.Epoch || authority.PublicationGeneration != previous.Generation {
		return fmt.Errorf("carry position source authority: current authority is stale: %w", ErrPublicationAdmissionConflict)
	}
	result, err := tx.NewRaw(`UPDATE position_source_authority AS a
		SET publication_epoch=p.epoch,publication_generation=p.generation,updated_at=?
		FROM track_publication p
		WHERE a.position_id=p.position_id AND a.revision=? AND a.publication_epoch=? AND a.publication_generation=?
		  AND p.position_id=? AND p.epoch=? AND p.generation=?`,
		time.Now().UTC(), authority.Revision, previous.Epoch, previous.Generation, next.PositionID, next.Epoch, next.Generation).Exec(ctx)
	if err != nil {
		return fmt.Errorf("carry position source authority: update authority: %w", err)
	}
	updated, err := checkPositionSourceAuthorityWrite(ctx, tx, result, next.PositionID, next.Epoch, next.Generation)
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("carry position source authority: revision changed: %w", ErrPublicationAdmissionConflict)
	}
	return nil
}

// ReadPositionSourceAuthority returns nil for unknown or stale evidence. In
// particular, a legacy publication is never assigned authority by inference.
func (repository *SetupManagerRepository) ReadPositionSourceAuthority(ctx context.Context, positionID uuid.UUID) (*PositionSourceAuthority, error) {
	var authority PositionSourceAuthority
	err := repository.db.NewSelect().Model(&authority).Join("JOIN track_publication AS current ON current.position_id = position_source_authority.position_id").
		Where("position_source_authority.position_id = ? AND position_source_authority.publication_epoch = current.epoch AND position_source_authority.publication_generation = current.generation", positionID).Scan(ctx)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read position source authority: %w", err)
	}
	return &authority, nil
}

func readCurrentSourceAuthorityTx(ctx context.Context, tx bun.IDB, positionID, epoch, generation uuid.UUID) (*CurrentSourceAuthority, error) {
	result := &CurrentSourceAuthority{Status: "missing"}
	var row struct {
		Revision              uuid.UUID `bun:"revision,type:uuid"`
		PublicationEpoch      uuid.UUID `bun:"publication_epoch,type:uuid"`
		PublicationGeneration uuid.UUID `bun:"publication_generation,type:uuid"`
		SourceLocationID      uuid.UUID `bun:"source_location_id,type:uuid"`
		MediaVariantID        uuid.UUID `bun:"media_variant_id,type:uuid"`
		SourceSHA256          []byte    `bun:"source_sha256"`
	}
	err := tx.NewRaw(`SELECT authority.revision,authority.publication_epoch,authority.publication_generation,
		authority.source_location_id,authority.media_variant_id,variant.source_sha256
		FROM position_source_authority authority
		LEFT JOIN media_variant variant ON variant.id=authority.media_variant_id
		WHERE authority.position_id=?`, positionID).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	result.Revision = row.Revision
	result.PublicationEpoch = row.PublicationEpoch
	result.PublicationGeneration = row.PublicationGeneration
	result.SourceLocationID = row.SourceLocationID
	result.MediaVariantID = row.MediaVariantID
	result.CanonicalSourceSHA256 = append([]byte(nil), row.SourceSHA256...)
	result.Status = "present"
	if row.PublicationEpoch != epoch || row.PublicationGeneration != generation {
		result.Status = "stale"
	}
	return result, nil
}
