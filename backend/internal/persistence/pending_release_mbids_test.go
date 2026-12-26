package persistence

import (
	"slices"
	"testing"
)

func TestPendingReleaseMBIDs(t *testing.T) {
	t.Parallel()
	previous := []string{"a", "b"}
	current := []string{"a", "b", "c"}
	pending := pendingReleaseMBIDs(previous, []string{"b"}, current)
	if !slices.Equal(pending, []string{"b", "c"}) {
		t.Fatalf("accumulated pending releases = %v", pending)
	}
	if got := pendingReleaseMBIDs(current, pending, []string{"a", "c"}); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("after removal = %v", got)
	}
	if got := pendingReleaseMBIDs(current, nil, []string{"c", "a", "b"}); len(got) != 0 {
		t.Fatalf("reorder queued %v", got)
	}
}
