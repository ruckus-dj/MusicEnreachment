//go:build integration

package migrations_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationCleanupWaitMigrationUpgradeAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	up, err := os.ReadFile("20261204120000_publication_cleanup_hold_wait.tx.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("20261204120000_publication_cleanup_hold_wait.tx.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, string(down)); err != nil {
		t.Fatalf("rollback fresh migration: %v", err)
	}
	// Simulate the development database where the edited baseline had already
	// supplied the column before the additive migration was applied.
	if _, err := db.ExecContext(ctx, `ALTER TABLE publication_source_cleanup_request ADD COLUMN waiting_for_analysis boolean NOT NULL DEFAULT false`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, string(up)); err != nil {
		t.Fatalf("upgrade with existing analysis column: %v", err)
	}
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
			{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{position, release, track}},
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
	if _, err := db.ExecContext(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "retained publication cleanup analysis waits") {
		t.Fatalf("rollback with retained analysis wait = %v", err)
	}
	if _, err := db.NewRaw(`DELETE FROM publication_source_cleanup_request WHERE originating_operation_id=?`, origin).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, string(down)); err != nil {
		t.Fatalf("rollback after clearing wait: %v", err)
	}
	var exists bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema='public' AND table_name='publication_source_cleanup_request' AND column_name='waiting_for_analysis')`).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("analysis wait column after rollback = %v, %v", exists, err)
	}
}
