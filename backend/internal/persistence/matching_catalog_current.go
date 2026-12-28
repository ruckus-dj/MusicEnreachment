package persistence

import (
	"context"
	"fmt"
	"slices"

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
	const candidates = `WITH destination AS (
			SELECT local_release_id FROM provider_local_release
			WHERE provider_id=? AND provider_release_id=?
		)
		SELECT local_release_id FROM destination
		UNION SELECT release_id FROM metadata_edition WHERE provider_id=? AND provider_release_id=?
		UNION SELECT r.release_id FROM release_track r
			JOIN track_source s ON s.track_id=r.track_id WHERE s.media_variant_id IN (?)
		UNION SELECT r.release_id FROM release_track r
			JOIN track_publication p ON p.position_id=r.id
			JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
			WHERE p.source_sha256 IN (?)
		ORDER BY 1`
	readAlbums := func() ([]uuid.UUID, error) {
		var albums []uuid.UUID
		err := tx.NewRaw(candidates, providerID, releaseID, providerID, releaseID,
			bun.List(variants), bun.List(variants)).Scan(ctx, &albums)
		if err != nil {
			return nil, fmt.Errorf("read albums for first publication: %w", err)
		}
		return albums, nil
	}
	albums, err := readAlbums()
	if err != nil {
		return err
	}
	if err := lockMatchingDestinations(ctx, tx, albums, providerID, []uuid.UUID{releaseID}); err != nil {
		return err
	}
	// A move during discovery may have added a different owner. Do not
	// acquire that owner's bindings below the already locked positions.
	current, err := readAlbums()
	if err != nil {
		return err
	}
	if !slices.Equal(albums, current) {
		return ErrIncomingMatchConflict
	}
	if err := rejectPublishedAlbums(ctx, tx, albums); err != nil || len(albums) == 0 {
		return err
	}
	return matchingDestinationError(guardMatchingAlbumAuthority(ctx, tx, albums, releaseID))
}

func rejectPublishedAlbums(ctx context.Context, tx bun.Tx, albums []uuid.UUID) error {
	for _, id := range albums {
		var published bool
		if err := tx.NewRaw(matchingAlbumCurrentSQL, id).Scan(ctx, &published); err != nil {
			return err
		}
		if published {
			return ErrMatchingAlbumReview
		}
	}
	return nil
}
