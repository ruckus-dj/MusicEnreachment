//go:build integration

package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestBaselineRollbackRefusesPublicationCleanupWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	release, track, position, origin, artist := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, row := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_artist(id) VALUES (?)`, []any{artist}},
			{`INSERT INTO local_release(id) VALUES (?)`, []any{release}},
			{`INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?)`, []any{release, artist}},
			{`INSERT INTO local_track(id) VALUES (?)`, []any{track}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{position, release, track}},
			{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,'refresh_genre_catalog_v1','succeeded','complete','{}'::jsonb,now())`, []any{origin}},
			{`INSERT INTO publication_source_cleanup_request(originating_operation_id,position_id,output_epoch,publication_generation,waiting_for_analysis) VALUES (?,?,?,?,true)`, []any{origin, position, uuid.New(), uuid.New()}},
		} {
			if _, err := tx.NewRaw(row.query, row.args...).Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded retained publication cleanup analysis wait")
	}
	var retained bool
	if err := db.NewRaw(`SELECT waiting_for_analysis FROM publication_source_cleanup_request WHERE originating_operation_id=?`, origin).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("cleanup wait after refused rollback = %v, %v", retained, err)
	}
}
