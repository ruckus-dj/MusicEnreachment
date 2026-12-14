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

func TestPublicationPreparedLyricsSchemaPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.Open(t)
	testpostgres.Reset(t, database)
	ctx := context.Background()
	if err := migrations.Apply(ctx, database); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	var columns int
	if err := database.NewRaw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name='track_publication_attempt'
		AND column_name='prepared_lyrics' AND data_type='jsonb' AND is_nullable='YES'`).Scan(ctx, &columns); err != nil || columns != 1 {
		t.Fatalf("nullable prepared_lyrics JSONB column count = %d, %v; want one", columns, err)
	}
	var constraints int
	if err := database.NewRaw(`SELECT count(*) FROM pg_constraint
		WHERE conrelid='public.track_publication_attempt'::regclass
		AND conname='track_publication_attempt_prepared_lyrics_object'`).Scan(ctx, &constraints); err != nil || constraints != 1 {
		t.Fatalf("prepared_lyrics object constraint count = %d, %v; want one", constraints, err)
	}
}

func TestPublicationPreparedLyricsRollbackRefusesRetainedAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.Open(t)
	testpostgres.Reset(t, database)
	ctx := context.Background()
	if err := migrations.Apply(ctx, database); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	releaseID, trackID, positionID, operationID, epoch, artistID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id) VALUES (?)`, artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'prepared lyrics rollback')`, releaseID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, releaseID, artistID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'prepared lyrics rollback')`, trackID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`, positionID, releaseID, trackID); err != nil {
		t.Fatal(err)
	}
	if err := database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,'publish_track_v1','queued','queued',jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'))`,
			operationID, positionID, epoch); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
			(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest,prepared_lyrics)
			VALUES (?,?,?,?,'audio','queued','{}','{}','{"source":"none","lyrics":"","sha256":"","warning_code":""}'::jsonb)`,
			operationID, positionID, epoch, uuid.New())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, database); err == nil {
		t.Fatal("rollback discarded retained prepared lyrics authority")
	}
	var retained bool
	if err := database.NewRaw(`SELECT to_regclass('public.track_publication_attempt') IS NOT NULL`).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("attempt table after refused rollback = %t, %v", retained, err)
	}
	var prepared string
	if err := database.NewRaw(`SELECT prepared_lyrics->>'source' FROM track_publication_attempt WHERE operation_id=?`, operationID).Scan(ctx, &prepared); err != nil || prepared != "none" {
		t.Fatalf("prepared lyrics after refused rollback = %q, %v; want retained", prepared, err)
	}
}
