package persistence

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
)

func TestLocalCatalogResultAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// With the slot occupied no waiter may even try to open a transaction.
		store := NewIncomingMatchCandidateRepository(nil)
		if err := store.acquireLocalResult(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 3)
		go func() {
			_, err := store.ReadLocalCatalogResult(ctx, uuid.UUID{1}, 1, nil)
			done <- err
		}()
		go func() {
			done <- store.SaveLocalCatalogResult(ctx, uuid.UUID{2}, 1, LocalCatalogResult{Failure: &LocalComparisonFailure{}})
		}()
		go func() {
			done <- store.SaveLocalCatalogResult(ctx, uuid.UUID{3}, 1, LocalCatalogResult{Changes: &LocalEditionChanges{}})
		}()
		next := make(chan error, 1)
		go func() { next <- store.acquireLocalResult(t.Context()) }()
		synctest.Wait()
		if len(done) != 0 || len(next) != 0 {
			t.Fatal("Local result waiter passed the active owner")
		}
		cancel()
		for range 3 {
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("waiting for Local transaction: %v", err)
			}
		}
		synctest.Wait()
		if len(next) != 0 {
			t.Fatal("canceled waiter released the active owner")
		}
		store.releaseLocalResult()
		if err := <-next; err != nil {
			t.Fatal(err)
		}
		store.releaseLocalResult()
		if err := store.acquireLocalResult(ctx); !errors.Is(err, context.Canceled) || len(store.localResultGate) != 0 {
			t.Fatalf("canceled admission with a free slot: %v", err)
		}
	})
}
