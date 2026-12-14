//go:build integration

package persistence

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMissingSourceCleanupDeliveryRetainsExactAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, repo, _ := publicationSourceCleanupReadyFixture(t)
	client := newSourceRepublishRiverClient(t, ctx, f.db)
	admitted, err := repo.AdmitPublicationSourceCleanup(ctx, PublicationSourceCleanupAdmission{
		PositionID: f.guard.ExpectedPositionID, ExpectedEpoch: f.guard.Epoch, ExpectedGeneration: f.guard.CandidateGeneration,
	}, client)
	if err != nil || admitted.OperationID == uuid.Nil {
		t.Fatalf("admit source cleanup = %+v, %v", admitted, err)
	}
	old, err := repo.GetOperation(ctx, admitted.OperationID)
	if err != nil || old.RiverJobID == nil {
		t.Fatalf("original operation = %+v, %v", old, err)
	}
	readOwner := func() SourceCleanupOwner {
		t.Helper()
		var owner SourceCleanupOwner
		if err := f.db.NewSelect().Model(&owner).Where("operation_id=?", old.ID).Scan(ctx); err != nil {
			t.Fatal(err)
		}
		return owner
	}
	owner := readOwner()
	if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *old.RiverJobID); err != nil {
		t.Fatal(err)
	}
	insertErr := errors.New("injected insert failure")
	repo.SetRiverInserter(&publicationSourceCleanupTestInserter{err: insertErr})
	if changed, err := repo.RestoreMissingMaintenanceDelivery(ctx, old); changed || !errors.Is(err, insertErr) {
		t.Fatalf("replacement with failed insert = %t, %v", changed, err)
	}
	rolledBack := readOwner()
	if rolledBack.OwnerUUID != owner.OwnerUUID || rolledBack.RiverJobID != owner.RiverJobID || rolledBack.ApplicationAttempt != owner.ApplicationAttempt {
		t.Fatalf("failed insertion changed owner identity or fence: %+v", rolledBack)
	}

	repo.SetRiverInserter(client)
	// Redelivery and the subsequent claim can both coexist with a source
	// writer using compatibility, without changing the cleanup reservation.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	holder, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if err := lockSourceMutationCompatibility(ctx, holder); err != nil {
		t.Fatal(err)
	}
	if err := repo.CatchUpMissingMaintenanceDeliveries(ctx, *old.RiverJobID); err != nil {
		t.Fatal(err)
	}
	current, err := repo.GetOperation(ctx, old.ID)
	if err != nil || current.RiverJobID == nil || *current.RiverJobID == *old.RiverJobID || current.Attempt != old.Attempt+1 ||
		!bytes.Equal(old.InputSnapshot, current.InputSnapshot) {
		t.Fatalf("replacement did not preserve the exact command: %+v, %v", current, err)
	}
	replacement := readOwner()
	if replacement.OwnerUUID != owner.OwnerUUID || replacement.ItemID != owner.ItemID || replacement.SourceLocationID != owner.SourceLocationID ||
		replacement.WorkID != owner.WorkID || replacement.ApplicationAttempt != current.Attempt || replacement.RiverJobID != *current.RiverJobID {
		t.Fatalf("replacement changed owners or did not rebind the fence: %+v", replacement)
	}
	if changed, err := repo.RestoreMissingMaintenanceDelivery(ctx, old); changed || err != nil {
		t.Fatalf("stale fence restored a second delivery: %t, %v", changed, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, *current.RiverJobID); err != nil {
		t.Fatal(err)
	}
	guard := PublicationSourceCleanupDeliveryGuard{
		OperationID: current.ID, ApplicationAttempt: current.Attempt, RiverJobID: *current.RiverJobID, RiverAttempt: 1,
		ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: "test-claim", Epoch: f.guard.Epoch, PositionID: f.guard.ExpectedPositionID,
	}
	if result, err := repo.ClaimPublicationSourceCleanupDelivery(ctx, guard); result != PublicationDeliveryAcquired || err != nil {
		t.Fatalf("claim replacement delivery = %s, %v", result, err)
	}
	if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *current.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if changed, err := repo.RestoreMissingMaintenanceDelivery(ctx, current); changed || err != nil {
		t.Fatalf("missing River row was mistaken for a released claim: %t, %v", changed, err)
	}
}

func TestMissingSourceCleanupRetryDeliveryRequiresCompleteOwnershipPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, fixture, repo, _, originalID := failedPublicationSourceCleanupForRetry(t)
	inserter := new(publicationSourceCleanupTestInserter)
	repo.SetRiverInserter(inserter)
	admitted, err := repo.AdmitPublicationSourceCleanupExplicitRetry(ctx, originalID, inserter)
	if err != nil || admitted.OperationID == uuid.Nil {
		t.Fatalf("admit cleanup retry: %+v, %v", admitted, err)
	}
	old, err := repo.GetOperation(ctx, admitted.OperationID)
	if err != nil || old.RiverJobID == nil {
		t.Fatalf("read retry operation: %+v, %v", old, err)
	}
	var ref SourceCleanupExplicitRetryItem
	if err := fixture.db.NewRaw(`SELECT i.* FROM source_cleanup_explicit_retry_item i
		JOIN source_cleanup_explicit_retry g ON g.id=i.retry_id WHERE g.recovery_operation_id=? ORDER BY i.item_id LIMIT 1`, old.ID).Scan(ctx, &ref); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.NewRaw(`DELETE FROM river_job WHERE id=?`, *old.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.NewRaw(`DELETE FROM source_cleanup_explicit_retry_item WHERE retry_id=? AND item_id=?`, ref.RetryID, ref.ItemID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if restored, err := repo.RestoreMissingMaintenanceDelivery(ctx, old); err != nil || restored {
		t.Fatalf("restore retry with incomplete item ownership = %t, %v", restored, err)
	}
	if _, err := fixture.db.NewInsert().Model(&ref).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if restored, err := repo.RestoreMissingMaintenanceDelivery(ctx, old); err != nil || !restored {
		t.Fatalf("restore retry with complete item ownership = %t, %v", restored, err)
	}
}
