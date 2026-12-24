//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestSettleMusicBrainzPublicationDeltaPostgreSQL(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, tc := range []struct {
		name        string
		unavailable bool
		sameDigest  bool
		newer       bool
		wantPresent bool
	}{
		{name: "exact delta", sameDigest: true},
		{name: "newer delta", wantPresent: true},
		{name: "same digest at a newer generation", sameDigest: true, newer: true, wantPresent: true},
		{name: "unavailable payload", unavailable: true, sameDigest: true, wantPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ctx, epoch, position := seedPendingPublication(t, db)
			if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,?,'{}','{}','{}','{}',1,now())`, position, epoch, uuid.New(), position.String()+".flac"); err != nil {
					return err
				}
				return requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{musicbrainzMetadataReconciliationScope, "other"})
			}); err != nil {
				t.Fatal(err)
			}
			admitted := PublicationMusicBrainzDelta{AfterTags: map[string][]string{"TITLE": {"B"}}}
			stored := admitted
			if !tc.sameDigest {
				stored.AfterTags = map[string][]string{"TITLE": {"B"}, "BARCODE": {"C"}}
			}
			data, err := json.Marshal(stored)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.unavailable {
				if tc.newer {
					if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						return requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{musicbrainzMetadataReconciliationScope})
					}); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := repo.db.ExecContext(ctx, `UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
					WHERE output_epoch=? AND position_id=? AND scope=?`, string(data), epoch, position, musicbrainzMetadataReconciliationScope); err != nil {
					t.Fatal(err)
				}
			}
			err = repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				var generation int64
				if err := tx.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
					WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &generation); err != nil {
					return err
				}
				return settleMusicBrainzPublicationDeltaTx(ctx, tx, epoch, position, &PublicationProviderTagInput{
					Refresh: &PublicationProviderTagRefresh{DeltaDigest: admitted.Digest(), ObservedGeneration: 1},
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			var present bool
			if err := repo.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_reconciliation_dirty_scope
				WHERE output_epoch=? AND position_id=? AND scope=?)`, epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &present); err != nil || present != tc.wantPresent {
				t.Fatalf("metadata scope present=%v want=%v err=%v", present, tc.wantPresent, err)
			}
			var other int
			if err := repo.db.NewRaw(`SELECT count(*) FROM publication_reconciliation_dirty_scope
				WHERE output_epoch=? AND position_id=? AND scope='other' AND generation=1`, epoch, position).Scan(ctx, &other); err != nil || other != 1 {
				t.Fatalf("independent scope=%d err=%v", other, err)
			}
		})
	}
}
