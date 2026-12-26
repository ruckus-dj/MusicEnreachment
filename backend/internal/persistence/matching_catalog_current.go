package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// The caller holds the source fences. Serialize missing destinations with
// ensureLocalRelease before reading the binding in a fresh statement.
func guardMatchingFirstPublication(ctx context.Context, tx bun.Tx, providerID, releaseID uuid.UUID, variants []domain.MediaVariantID) error {
	if len(variants) == 0 {
		return ErrIncomingMatchConflict
	}
	if err := lockAutomaticBinding(ctx, tx, "release", providerID, releaseID); err != nil {
		return err
	}
	// A CURRENT file can outlive its track_source link. Include both routes
	// and lock each album once, in the same order for either catalog.
	var albums []uuid.UUID
	if err := tx.NewRaw(`WITH destination AS (
			SELECT local_release_id FROM provider_local_release
			WHERE provider_id=? AND provider_release_id=? FOR UPDATE
		)
		SELECT local_release_id FROM destination
		UNION SELECT r.release_id FROM release_track r
			JOIN track_source s ON s.track_id=r.track_id WHERE s.media_variant_id IN (?)
		UNION SELECT r.release_id FROM release_track r
			JOIN track_publication p ON p.position_id=r.id
			JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
			WHERE p.source_sha256 IN (?)
		ORDER BY 1`, providerID, releaseID, bun.List(variants), bun.List(variants)).Scan(ctx, &albums); err != nil {
		return fmt.Errorf("read albums for first publication: %w", err)
	}
	for _, id := range albums {
		published, err := lockMatchingAlbumCurrent(ctx, tx, id)
		if err != nil {
			return err
		}
		if published {
			return ErrMatchingAlbumReview
		}
	}
	if len(albums) == 0 {
		return nil
	}
	return guardMatchingAlbumAuthority(ctx, tx, albums)
}
