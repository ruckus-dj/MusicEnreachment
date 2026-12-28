package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/uptrace/bun"
)

func isMatchingWriteContention(err error) bool {
	switch deliverydiagnostic.SQLStateOf(err) {
	case "40P01", "40001":
		return true
	default:
		return false
	}
}

// Synchronous callers can retry a rolled-back confirmation. Deliveries
// instead pass the original database error to their existing retry path.
func matchingWriteConflict(err error) error {
	if isMatchingWriteContention(err) {
		return errors.Join(ErrIncomingMatchConflict, err)
	}
	return err
}

func isMusicBrainzEligibilityViolation(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		return false
	}
	switch pgErr.ConstraintName {
	case "musicbrainz_artist_binding_eligible_fk", "musicbrainz_recording_binding_eligible_fk",
		"musicbrainz_release_binding_eligible_fk", "musicbrainz_track_binding_eligible_fk",
		"musicbrainz_alias_old_retired_fk", "musicbrainz_alias_target_eligible_fk",
		"musicbrainz_retired_identity_alias_fk":
		return true
	default:
		return false
	}
}

func isMusicBrainzBindingKeyConflict(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return false
	}
	switch pgErr.ConstraintName {
	case "metadata_edition_owner", "provider_local_artist_pkey", "provider_local_recording_pkey", "provider_local_release_pkey", "provider_local_track_pkey":
		return true
	default:
		return false
	}
}

// insertMatchingBinding only creates bindings inferred from matching evidence.
// Explicit rematch moves are separate: they can intentionally revive an
// identity retired by a manual receipt, but not an accepted alias.
func insertMatchingBinding(ctx context.Context, tx bun.Tx, kind string, providerID, entityID, localID uuid.UUID, method string, origin any) error {
	var providerColumn, retired string
	var retiredArgs []any
	graph := musicBrainzGraphCapture{providerID: providerID}
	switch kind {
	case "artist", "recording":
		providerColumn = "provider_" + kind + "_id"
		retired = `SELECT 1 FROM ` + manualEntityRetirements + ` receipt
			WHERE provider_id=? AND entity_kind=? AND old_provider_entity_id=?`
		retiredArgs = []any{providerID, kind, entityID}
	case "release", "track":
		providerColumn = "provider_" + kind + "_id"
		// Track eligibility against manual retirement follows its release.
		// A live release opened by explicit rebind can accept track mappings.
		retired = `SELECT 1 FROM musicbrainz_manual_release_receipt receipt
			JOIN provider_release previous ON previous.provider_id=receipt.provider_id
				AND previous.provider_key=receipt.retired_mbid::text
			WHERE previous.provider_id=?`
		retiredArgs = []any{providerID, entityID}
		if kind == "release" {
			retired += ` AND previous.id=?`
		} else {
			retired += ` AND EXISTS (SELECT 1 FROM provider_release_track track
				WHERE track.provider_id=previous.provider_id AND track.release_id=previous.id AND track.id=?)
				AND NOT EXISTS (SELECT 1 FROM provider_local_release live
					WHERE live.provider_id=previous.provider_id AND live.provider_release_id=previous.id)`
		}
	default:
		return ErrIncomingMatchConflict
	}
	if kind == "artist" {
		var key string
		if err := tx.NewRaw(`SELECT binding_provider_key FROM provider_artist WHERE provider_id=? AND id=?`,
			providerID, entityID).Scan(ctx, &key); err != nil {
			return fmt.Errorf("read artist binding graph key: %w", err)
		}
		if err := graph.observe(ctx, tx, kind, key); err != nil {
			return err
		}
	}

	if err := bindingidentity.ProvisionEntity(ctx, tx, kind, providerID, entityID); err != nil {
		return err
	}
	args := append([]any{providerID, entityID, localID, method, origin}, retiredArgs...)
	n, err := writeCatalogBinding(ctx, tx, kind, bindingidentity.InsertProvisionedSQL(kind, `
		SELECT ?::uuid,?::uuid,?::uuid,?,?::text WHERE NOT EXISTS (`+retired+`)
		`, `ON CONFLICT (provider_id,`+providerColumn+`) DO NOTHING`), args...)
	if isMusicBrainzEligibilityViolation(err) || isMusicBrainzBindingKeyConflict(err) {
		return errors.Join(ErrIncomingMatchConflict, err)
	}
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrIncomingMatchConflict
	}

	// A concurrent explicit rematch can vacate the conflicting key while
	// the INSERT waits on uniqueness. Read the receipt with a new snapshot,
	// not one where the old binding was still present. The write rolls back
	// if it would otherwise resurrect an identity retired by that rematch.
	var isRetired bool
	if err := tx.NewRaw(`SELECT EXISTS (`+retired+`)`, retiredArgs...).Scan(ctx, &isRetired); err != nil {
		return fmt.Errorf("check manual retirement after inserting matching binding: %w", err)
	}
	if isRetired {
		return ErrIncomingMatchConflict
	}
	if err := graph.advance(ctx, tx); err != nil {
		if errors.Is(err, errMusicBrainzMergeStale) {
			return errors.Join(ErrIncomingMatchConflict, err)
		}
		return matchingWriteConflict(err)
	}
	if kind == "artist" {
		if err := resetPublishedArtist(ctx, tx, providerID, entityID, localID); err != nil {
			return err
		}
	}
	return notifyProviderLocalBindings(ctx, tx, kind, localID)
}
