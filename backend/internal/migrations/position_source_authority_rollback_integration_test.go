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

func TestPositionSourceAuthorityRollbackRefusesLiveStatePostgreSQL(t *testing.T) {
	for _, scenario := range []string{"current authority", "retained authority attempt"} {
		t.Run(scenario, func(t *testing.T) {
			db := testpostgres.Open(t)
			testpostgres.Reset(t, db)
			ctx := context.Background()
			if err := migrations.Apply(ctx, db); err != nil {
				t.Fatalf("apply baseline migrations: %v", err)
			}
			releaseID, trackID, positionID, artistID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id) VALUES (?)`, artistID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'authority rollback')`, releaseID); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, releaseID, artistID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'authority rollback')`, trackID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, positionID, releaseID, trackID); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "current authority":
				if _, err := db.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'Track.flac','{}','{}','{}','{}',1,now())`, positionID, uuid.New(), uuid.New()); err != nil {
					t.Fatal(err)
				}
				var epoch, generation uuid.UUID
				if err := db.NewRaw(`SELECT epoch,generation FROM track_publication WHERE position_id=?`, positionID).Scan(ctx, &epoch, &generation); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `INSERT INTO position_source_authority(position_id,mode,revision,publication_epoch,publication_generation,source_location_id,media_variant_id) VALUES (?,'manual',?,?,?,?,?)`, positionID, uuid.New(), epoch, generation, uuid.New(), make([]byte, 32)); err != nil {
					t.Fatal(err)
				}
			case "retained authority attempt":
				operationID := uuid.New()
				epoch := uuid.New()
				if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'publish_track_v1','queued','queued',jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'))`, operationID, positionID, epoch); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest) VALUES (?,?,?,?,'audio','queued','{"source_authority_mode":"manual"}','{}')`, operationID, positionID, epoch, uuid.New())
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
				t.Fatal("rollback discarded live source authority")
			}
			var retained bool
			if err := db.NewRaw(`SELECT to_regclass('public.position_source_authority') IS NOT NULL`).Scan(ctx, &retained); err != nil || !retained {
				t.Fatalf("authority table after refused rollback = %t, %v", retained, err)
			}
		})
	}
}
