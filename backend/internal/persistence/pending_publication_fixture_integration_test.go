//go:build integration

package persistence

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func pendingPublicationFixture(t *testing.T) (*SetupManagerRepository, context.Context, uuid.UUID, uuid.UUID) {
	t.Helper()
	return seedPendingPublication(t, openPublicationExecutionDB(t))
}

func seedPendingPublication(t *testing.T, db *bun.DB) (*SetupManagerRepository, context.Context, uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	position, release, track := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'reconciliation')`, release); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'track')`, track); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, position, release, track); err != nil {
			return err
		}
		return seedRecordingCreditBaselineTx(ctx, tx, position, track, "track", "Reconciliation artist")
	}); err != nil {
		t.Fatal(err)
	}
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	return NewSetupManagerRepository(db), ctx, epoch, position
}
