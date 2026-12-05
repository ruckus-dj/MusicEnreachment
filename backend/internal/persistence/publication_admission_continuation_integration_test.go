//go:build integration

package persistence

import (
	"context"
	"testing"

	"github.com/uptrace/bun"
)

func TestPublicationAdmissionContinuesMetadataScopePostgreSQL(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := reconciliationDeliveryFixture(t)
	reconciliationDeliveryRequest(t, repo, ctx, epoch, position, []string{musicbrainzMetadataReconciliationScope, "other"})
	const delta = `{"before_tags":{"TITLE":["A"]},"after_tags":{"TITLE":["B"]}}`
	if _, err := repo.db.ExecContext(ctx, `UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
		WHERE output_epoch=? AND position_id=? AND scope=?`, delta, epoch, position, musicbrainzMetadataReconciliationScope); err != nil {
		t.Fatal(err)
	}
	inserter := new(reconciliationDeliveryInserter)
	if changed, err := repo.DispatchPublicationReconciliationPosition(ctx, epoch, position, inserter); err != nil || !changed {
		t.Fatalf("dispatch changed=%v err=%v", changed, err)
	}
	job := inserter.ids[0]
	if _, err := repo.db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, job); err != nil {
		t.Fatal(err)
	}
	guard, result, err := repo.ClaimPublicationReconciliationDelivery(ctx, inserter.args[0].OperationID, job, 1)
	if err != nil || result != PublicationReconciliationClaimed {
		t.Fatalf("claim=%s err=%v", result, err)
	}
	err = repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := repo.continuePublicationReconciliationWith(ctx, tx, guard); err != nil {
			return err
		}
		acknowledged, err := repo.AcknowledgePublicationReconciliationDeliveryWith(ctx, tx, guard)
		if err == nil && !acknowledged {
			t.Error("delivery was not acknowledged")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := repo.db.NewRaw(`SELECT count(*) FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND generation>?`, epoch, position, guard.ObservedGeneration).Scan(ctx, &count); err != nil || count != 2 {
		t.Fatalf("successor scopes=%d err=%v", count, err)
	}
	var intact bool
	if err := repo.db.NewRaw(`SELECT provider_delta=?::jsonb FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=?`, delta, epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("metadata delta intact=%v err=%v", intact, err)
	}
}
