package service

import (
	"context"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type dirtyReadGroupingStore struct {
	refreshes int
}

func (*dirtyReadGroupingStore) ReadVisibleCount(context.Context) (int, bool, error) {
	return 0, false, nil
}

func (*dirtyReadGroupingStore) ReadPartition(context.Context) (persistence.IncomingGroupingPartition, error) {
	var partition persistence.IncomingGroupingPartition
	partition.State.NeedsRefresh = true
	return partition, nil
}

func (store *dirtyReadGroupingStore) Refresh(context.Context, persistence.IncomingGroupingCompute) error {
	store.refreshes++
	return nil
}

func (store *dirtyReadGroupingStore) RefreshIfNeeded(context.Context, persistence.IncomingGroupingCompute) error {
	store.refreshes++
	return nil
}

func (*dirtyReadGroupingStore) Confirm(context.Context, int64, persistence.IncomingGroupingCompute) error {
	return nil
}

func TestIncomingGroupingDirtySnapshotDoesNotRefresh(t *testing.T) {
	store := &dirtyReadGroupingStore{}
	groups := NewIncomingGroups(store).WithScheduledRefresh(func(context.Context) error {
		t.Fatal("snapshot scheduled a refresh")
		return nil
	})
	if _, err := groups.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := groups.Count(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.refreshes != 0 {
		t.Fatalf("read triggered %d refreshes", store.refreshes)
	}
	if _, err := groups.snapshot(t.Context(), false); err != ErrMatchingGroupingDirty {
		t.Fatalf("strict snapshot error = %v", err)
	}
}
