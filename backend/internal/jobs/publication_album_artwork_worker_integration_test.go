//go:build integration

package jobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// seedAutomaticAlbumArtworkRequest creates a synthetic grant with the exact
// local release and MusicBrainz binding used by current cover acquisition.
func seedAutomaticAlbumArtworkRequest(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID, mbid string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	delivery := insertAutomaticAlbumRequest(t, ctx, db, applyID)
	releaseID := uuid.New()
	artistID := uuid.New()
	providerID := uuid.New()
	providerReleaseID := uuid.New()
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,'Artwork Artist')`, artistID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?,'Artwork Album')`, releaseID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
			VALUES (?,0,?,'Artwork Artist','')`, releaseID, artistID).Exec(ctx); err != nil {
			return err
		}
		if err := tx.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')
			ON CONFLICT (code) DO UPDATE SET code=EXCLUDED.code RETURNING id`, providerID).Scan(ctx, &providerID); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title)
			VALUES (?,?,?,'Artwork Album')`, providerReleaseID, providerID, mbid).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method)
			VALUES (?,?,?,'manual')`, providerID, providerReleaseID, releaseID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`UPDATE publication_automatic_album SET release_id=? WHERE apply_operation_id=?`,
			releaseID, applyID).Exec(ctx)
		return err
	})
	if err != nil {
		t.Fatalf("seed automatic album artwork binding: %v", err)
	}
	return releaseID, delivery
}

func insertAutomaticAlbumRequest(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID) uuid.UUID {
	t.Helper()
	delivery := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The test owns no matching receipt chain; disable FK enforcement only
		// for this synthetic durable album request row.
		if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope)
			VALUES(?,?,?,?,'[{}]'::jsonb)`, applyID, delivery, uuid.New(), uuid.New()).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id) VALUES(?,1)`, applyID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return delivery
}
