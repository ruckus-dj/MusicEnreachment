//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/uptrace/bun"
)

func TestSettleMusicBrainzPublicationDeltaPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		unavailable bool
		sameDigest  bool
		wantPresent bool
	}{
		{name: "exact delta", sameDigest: true},
		{name: "newer delta", wantPresent: true},
		{name: "unavailable payload", unavailable: true, sameDigest: true, wantPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ctx, epoch, position := reconciliationDeliveryFixture(t)
			reconciliationDeliveryRequest(t, repo, ctx, epoch, position, []string{musicbrainzMetadataReconciliationScope, "other"})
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
				if _, err := repo.db.ExecContext(ctx, `UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
					WHERE output_epoch=? AND position_id=? AND scope=?`, string(data), epoch, position, musicbrainzMetadataReconciliationScope); err != nil {
					t.Fatal(err)
				}
			}
			err = repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				exists, err := lockPublicationReconciliationRequest(ctx, tx, epoch, position)
				if err != nil {
					return err
				}
				if !exists {
					t.Fatal("request missing")
				}
				return settleMusicBrainzPublicationDeltaTx(ctx, tx, epoch, position, admitted.Digest())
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
