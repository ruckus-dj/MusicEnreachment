//go:build integration

package migrations_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationCoverDerivativeMigrationDropsRegenerableCache(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	testpostgres.Reset(t, db)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply current migrations: %v", err)
	}
	original := sha256.Sum256([]byte("regenerable cover"))
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_cover_derivative
		(original_sha256, transform_version, state) VALUES (?, ?, 'unusable')`,
		original[:], persistence.PublicationCoverTransformVersion); err != nil {
		t.Fatalf("insert regenerable derivative: %v", err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err != nil {
		t.Fatalf("rollback with only regenerable derivative cache: %v", err)
	}
	if relationName(t, db, "publication_cover_derivative") != nil {
		t.Fatal("derivative cache table remains after rollback")
	}
}

func TestPublicationCoverDerivativeMigrationRefusesRetainedReceipt(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	testpostgres.Reset(t, db)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply current migrations: %v", err)
	}
	operationID, _ := insertMatchingCurrentSchemaScope(t, ctx, db)
	releaseID, trackID, positionID, artistID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, seed := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_artist(id) VALUES (?)`, []any{artistID}},
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{releaseID}},
			{`INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, []any{releaseID, artistID}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{trackID}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,medium,position) VALUES (?,?,?,0,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{positionID, releaseID, trackID}},
			{`INSERT INTO track_publication_attempt
				(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
				VALUES (?,?,?,?,'audio','queued','{}'::jsonb,'{}'::jsonb)`, []any{operationID, positionID, uuid.New(), uuid.New()}},
		} {
			if _, err := tx.NewRaw(seed.query, seed.args...).Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed retained publication attempt: %v", err)
	}
	original := []byte("retained original")
	digest := sha256.Sum256(original)
	generation := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_cover_derivative
		(original_sha256, transform_version, state, png_bytes, png_sha256, png_size)
		VALUES (?, ?, 'ready', ?, ?, ?)`,
		digest[:], persistence.PublicationCoverTransformVersion, original, digest[:], len(original)); err != nil {
		t.Fatalf("insert referenced derivative: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_attempt_cover_input
		(operation_id,position_id,release_id,authority_revision,authority_mode,state,generation,image_bytes,image_mime,image_sha256,image_size,cover_transform_version)
		VALUES (?,?,?,1,'automatic','value',?,?,?,?,?,?)`,
		operationID, positionID, releaseID, generation, original, "image/png", digest[:], len(original),
		persistence.PublicationCoverTransformVersion); err != nil {
		t.Fatalf("insert retained cover receipt: %v", err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded a publication cover derivative referenced by a retained receipt")
	}
	if relationName(t, db, "publication_cover_derivative") == nil {
		t.Fatal("derivative table was removed after refused rollback")
	}
}
