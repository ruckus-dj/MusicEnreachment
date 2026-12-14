package testpostgres

import (
	"context"
	"fmt"
	"testing"

	"github.com/uptrace/bun"
)

// SeedCatalogRevisions supplies initial revision rows for owners inserted by
// raw SQL fixtures. Call once after constructing a fixture and before running
// repository code. It does not simulate changes to already-observed edges.
func SeedCatalogRevisions(t testing.TB, db *bun.DB) {
	t.Helper()
	if err := db.RunInTx(t.Context(), nil, SeedCatalogRevisionsTx); err != nil {
		t.Fatal(err)
	}
}

func SeedCatalogRevisionsTx(ctx context.Context, tx bun.Tx) error {
	if _, err := tx.ExecContext(ctx, `WITH owners(scope,owner_id) AS (
		SELECT 'edition',id FROM local_release
		UNION ALL SELECT 'recording_binding',id FROM local_recording
		UNION ALL SELECT 'recording_positions',id FROM local_recording
		UNION ALL SELECT 'track_binding',id FROM local_track
		UNION ALL SELECT 'provider_release',id FROM provider_release
		UNION ALL SELECT 'release_layout',id FROM provider_release
		UNION ALL SELECT 'provider_recording',id FROM provider_recording
		UNION ALL SELECT 'recording_layout',id FROM provider_recording
		UNION ALL SELECT 'provider_track',id FROM provider_release_track
		UNION ALL SELECT 'track_layout',id FROM provider_release_track
	), initial AS (
		SELECT o.scope,o.owner_id,nextval('public.catalog_edge_revision_seq') AS revision
		FROM owners o LEFT JOIN catalog_edge_revision r USING (scope,owner_id)
		WHERE r.owner_id IS NULL
	)
	INSERT INTO catalog_edge_revision(scope,owner_id,revision,base_revision)
	SELECT scope,owner_id,revision,revision FROM initial ON CONFLICT DO NOTHING`); err != nil {
		return fmt.Errorf("seed fixture catalog revisions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO track_edition_revision(track_id,revision)
		SELECT t.id,1 FROM local_track t LEFT JOIN track_edition_revision r ON r.track_id=t.id
		WHERE r.track_id IS NULL ON CONFLICT DO NOTHING`); err != nil {
		return fmt.Errorf("seed fixture track edition revisions: %w", err)
	}
	return nil
}
