//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

func TestReturnInterruptedPublicationSourceCleanupPostgreSQL(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	t.Run("before execution starts", func(t *testing.T) {
		fixture, repo, _ := publicationSourceCleanupReadyFixtureWithDatabase(t, db, uuid.NewString())
		guard, operationID := admitAndClaimSourceCleanup(t, t.Context(), fixture, repo)
		if returned, err := repo.ReturnPublicationSourceCleanupDelivery(t.Context(), guard, nil); err != nil || !returned {
			t.Fatalf("return before start = %t, %v", returned, err)
		}
		var count int
		if err := fixture.db.NewRaw(`SELECT count(*) FROM source_cleanup_owner WHERE operation_id=? AND river_job_id=?`,
			operationID, guard.RiverJobID).Scan(t.Context(), &count); err != nil || count != 1 {
			t.Fatalf("queued reservation count = %d, %v", count, err)
		}
		if outcome, err := repo.ClaimPublicationSourceCleanupDelivery(t.Context(), guard); err != nil || outcome != PublicationDeliveryAcquired {
			t.Fatalf("claim after return = %q, %v", outcome, err)
		}
	})
	t.Run("cancel after durable start but before native callback", func(t *testing.T) {
		ctx, fixture, repo, guard, operationID, itemID := setupStartedCleanupRemoval(t, db, uuid.NewString())
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		hook := &retryAfterStartHook{afterStart: cancel}
		repoWithBarrier := NewSetupManagerRepository(fixture.db.WithQueryHook(hook))
		outcome, proof, err := repoWithBarrier.RemovePublicationSourceCleanupItem(runCtx, guard, itemID,
			func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
				t.Error("native callback ran after delivery cancellation")
				return PublicationSourceCleanupNativeUnresolved, nil
			})
		if !hook.started || outcome != PublicationSourceCleanupRemovalBlocked || proof == nil || proof.startUnacknowledged ||
			!errors.Is(err, context.Canceled) {
			t.Fatalf("cancel after durable start: %q, proof=%+v, %v (committed=%t)", outcome, proof, err, hook.started)
		}
		if returned, err := repo.ReturnPublicationSourceCleanupDelivery(ctx, guard, proof); err != nil || !returned {
			t.Fatalf("return after cancellation = %t, %v", returned, err)
		}
		assertCleanupOperationState(t, ctx, repo, operationID, "queued", "queued")
	})
	t.Run("completed prefix is not repeated", func(t *testing.T) {
		ctx := t.Context()
		fixture, repo, variantID := publicationSourceCleanupReadyFixtureWithDatabase(t, db, uuid.NewString())
		if _, err := fixture.db.NewRaw(`UPDATE track_source SET decision_method='automatic',decision_origin='matching' WHERE media_variant_id=?`, variantID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		var work SourceAnalysisWork
		if err := fixture.db.NewSelect().Model(&work).Where("id IN (SELECT work_id FROM source_work_variant_identity WHERE media_variant_id=?)", variantID).Scan(ctx); err != nil {
			t.Fatal(err)
		}
		addCleanupRetrySourceCopies(t, ctx, fixture, work, "interrupted-second.flac")
		guard, operationID := admitAndClaimSourceCleanup(t, ctx, fixture, repo)
		if started, err := repo.StartPublicationSourceCleanupExecution(ctx, guard); err != nil || !started {
			t.Fatalf("start cleanup = %t, %v", started, err)
		}
		input, err := repo.LoadPublicationSourceCleanupDelivery(ctx, operationID)
		if err != nil || len(input.ItemIDs) != 2 {
			t.Fatalf("load cleanup = %+v, %v", input, err)
		}
		first, second := input.ItemIDs[0], input.ItemIDs[1]
		if outcome, _, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, first, successfulPublicationSourceCleanupRemoval); err != nil || outcome != PublicationSourceCleanupRemovalCompleted {
			t.Fatalf("complete first item = %q, %v", outcome, err)
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		outcome, proof, err := repo.RemovePublicationSourceCleanupItem(runCtx, guard, second, func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
			cancel()
			return PublicationSourceCleanupNativeNotRemoved, runCtx.Err()
		})
		if outcome != PublicationSourceCleanupRemovalBlocked || proof == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupt second item = %q, proof=%t, %v", outcome, proof != nil, err)
		}
		if returned, err := repo.ReturnPublicationSourceCleanupDelivery(ctx, guard, nil); err != nil || returned {
			t.Fatalf("return without exact no-mutation proof = %t, %v", returned, err)
		}
		stale := *proof
		stale.itemID = first
		if returned, err := repo.ReturnPublicationSourceCleanupDelivery(ctx, guard, &stale); err != nil || returned {
			t.Fatalf("return with mismatched proof = %t, %v", returned, err)
		}
		if returned, err := repo.ReturnPublicationSourceCleanupDelivery(ctx, guard, proof); err != nil || !returned {
			t.Fatalf("return interrupted suffix = %t, %v", returned, err)
		}
		input, err = repo.LoadPublicationSourceCleanupDelivery(ctx, operationID)
		if err != nil || len(input.ItemIDs) != 1 || input.ItemIDs[0] != second {
			t.Fatalf("resume input = %+v, %v; want second only", input, err)
		}
		guard.ClaimUUID, guard.DeliveryToken, guard.RiverAttempt = uuid.New(), uuid.NewString(), guard.RiverAttempt+1
		if _, err := fixture.db.NewRaw(`UPDATE river_job SET attempt=? WHERE id=?`, guard.RiverAttempt, guard.RiverJobID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if outcome, err := repo.ClaimPublicationSourceCleanupDelivery(ctx, guard); err != nil || outcome != PublicationDeliveryAcquired {
			t.Fatalf("claim suffix = %q, %v", outcome, err)
		}
		if started, err := repo.StartPublicationSourceCleanupExecution(ctx, guard); err != nil || !started {
			t.Fatalf("start suffix = %t, %v", started, err)
		}
		if outcome, _, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, second, successfulPublicationSourceCleanupRemoval); err != nil || outcome != PublicationSourceCleanupRemovalCompleted {
			t.Fatalf("complete suffix = %q, %v", outcome, err)
		}
		if settled, err := repo.SettlePublicationSourceCleanup(ctx, guard); err != nil || !settled {
			t.Fatalf("settle suffix = %t, %v", settled, err)
		}
		var completions int
		if err := fixture.db.NewRaw(`SELECT count(*) FROM source_cleanup_completion`).Scan(ctx, &completions); err != nil || completions != 2 {
			t.Fatalf("completed receipts = %d, %v; want both", completions, err)
		}
	})
	t.Run("start SQL acknowledgement failed before native callback", func(t *testing.T) {
		ctx, fixture, repo, guard, _, itemID := setupStartedCleanupRemoval(t, db, uuid.NewString())
		if _, err := fixture.db.ExecContext(ctx, `CREATE FUNCTION fail_cleanup_native_start() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN IF NEW.mutation_started_at IS NOT NULL THEN RAISE serialization_failure; END IF; RETURN NEW; END $$;
			CREATE CONSTRAINT TRIGGER fail_cleanup_native_start AFTER UPDATE ON source_cleanup_item
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_cleanup_native_start()`); err != nil {
			t.Fatal(err)
		}
		outcome, proof, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, itemID, func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
			t.Error("native callback ran without an acknowledged start")
			return PublicationSourceCleanupNativeUnresolved, nil
		})
		if outcome != PublicationSourceCleanupRemovalBlocked || proof == nil || !proof.startUnacknowledged ||
			deliverydiagnostic.SQLStateOf(err) != "40001" {
			t.Fatalf("start failure = %q, proof=%+v, %v", outcome, proof, err)
		}
		if returned, err := repo.ReturnPublicationSourceCleanupDelivery(ctx, guard, proof); err != nil || !returned {
			t.Fatalf("return after unacknowledged start = %t, %v", returned, err)
		}
	})
}
