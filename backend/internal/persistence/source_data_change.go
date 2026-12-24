package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

func notifySourceRootLibraryChanges(ctx context.Context, tx bun.IDB, rootID uuid.UUID) error {
	return notifySourceLibraryChanges(ctx, tx, `SELECT media_variant_id FROM source_location WHERE source_root_id=?`, rootID)
}

func notifySourceVariantLibraryChanges(ctx context.Context, tx bun.IDB, variantIDs []domain.MediaVariantID) error {
	if len(variantIDs) == 0 {
		return nil
	}
	return notifySourceLibraryChanges(ctx, tx, `SELECT unnest(ARRAY[?]::bytea[])`, bun.List(variantIDs))
}

func notifySourceLibraryChanges(ctx context.Context, tx bun.IDB, variantsSQL string, args ...any) error {
	if _, err := tx.NewRaw(`WITH linked_tracks AS (
		SELECT DISTINCT track_id FROM track_source WHERE media_variant_id IN (`+variantsSQL+`)
	), releases AS (
		SELECT DISTINCT position.release_id FROM release_track position JOIN linked_tracks USING (track_id)
	), changes AS (
		SELECT jsonb_build_object('scope','library-list') AS payload WHERE EXISTS (SELECT 1 FROM linked_tracks)
		UNION ALL SELECT jsonb_build_object('scope','library-release','id',release_id) FROM releases
		UNION ALL SELECT DISTINCT jsonb_build_object('scope','library-artist','id',artist_id)
		FROM release_artist JOIN releases USING (release_id)
	)
	SELECT pg_notify(?, payload::text) FROM changes`, append(args, DataChangeChannel)...).Exec(ctx); err != nil {
		return fmt.Errorf("notify library source changes: %w", err)
	}
	return nil
}

const sourceLocationChangeColumns = `old.media_variant_id AS old_variant, new.media_variant_id AS new_variant,
	(old.media_variant_id, old.source_root_id, old.relative_path, old.size_bytes, old.mtime, old.probe_status, old.safe_error)
	IS DISTINCT FROM
	(new.media_variant_id, new.source_root_id, new.relative_path, new.size_bytes, new.mtime, new.probe_status, new.safe_error) AS changed`

type sourceLocationChange struct {
	OldVariant *domain.MediaVariantID
	NewVariant *domain.MediaVariantID
	Changed    bool
}

func notifySourceLocationChanges(ctx context.Context, tx bun.IDB, changes []sourceLocationChange) error {
	var variants []domain.MediaVariantID
	for _, change := range changes {
		if !change.Changed {
			continue
		}
		if change.OldVariant != nil {
			variants = append(variants, *change.OldVariant)
		}
		if change.NewVariant != nil && !change.OldVariant.Equal(change.NewVariant) {
			variants = append(variants, *change.NewVariant)
		}
	}
	return notifySourceVariantLibraryChanges(ctx, tx, variants)
}

// Keep the same artist-search revision tracking and capture exactly the
// visible location change from the same write, including old associations.
func writeSourceLocationWithDataChange(ctx context.Context, tx bun.IDB, statement string, args ...any) (int, error) {
	var changes []sourceLocationChange
	if err := artistSearchWriteReturning(tx, artistSearchLocationMutation, statement,
		sourceLocationChangeColumns, `old_variant, new_variant, changed`, args...).Scan(ctx, &changes); err != nil {
		return 0, err
	}
	return len(changes), notifySourceLocationChanges(ctx, tx, changes)
}
