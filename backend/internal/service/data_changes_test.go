package service

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestDataChangesFansOutAndCoalescesDistinctScopes(t *testing.T) {
	t.Parallel()
	changes := NewDataChanges()
	first, second := changes.Subscribe(), changes.Subscribe()
	defer first.Close()
	defer second.Close()
	id := uuid.NewString()

	payload := fmt.Sprintf(`{"scope":"library-release","id":%q}`, id)
	changes.PublishNotification(payload)
	changes.PublishNotification(payload)
	changes.PublishNotification(`{"scope":"incoming-count"}`)
	changes.PublishNotification(`{"scope":"operation-changed"}`)
	changes.PublishNotification(`{"scope":"incoming-group","id":"bad id"}`)
	changes.PublishNotification(`{"scope":"library-list","id":"unexpected"}`)
	changes.PublishNotification(`{"scope":"all"}`)
	want := []DataChange{{Scope: "library-release", ID: id}, {Scope: "incoming-count"}}
	for _, sub := range []*DataChangeSubscription{first, second} {
		got := takeDataChanges(t, sub)
		if len(got) != len(want) || !slices.Contains(got, want[0]) || !slices.Contains(got, want[1]) {
			t.Fatalf("drained changes = %#v; want %#v", got, want)
		}
		select {
		case <-sub.Wake():
			t.Fatal("duplicate wake after draining")
		default:
		}
	}
}

func TestDataChangesResynchronizeAfterOverflowAndReconnect(t *testing.T) {
	t.Parallel()
	changes := NewDataChanges()
	sub := changes.Subscribe()
	defer sub.Close()
	for range maxPendingDataIDsPerScope + 1 {
		changes.PublishNotification(fmt.Sprintf(`{"scope":"incoming-group","id":%q}`, uuid.NewString()))
	}
	groupScope := []DataChange{{Scope: "incoming-group"}}
	if got := takeDataChanges(t, sub); !slices.Equal(got, groupScope) {
		t.Fatalf("overflow = %#v; want %#v", got, groupScope)
	}
	changes.PublishNotification(`{"scope":"library-list"}`)
	if got := takeDataChanges(t, sub); !slices.Equal(got, []DataChange{{Scope: "library-list"}}) {
		t.Fatalf("after drain = %#v; want a scoped change", got)
	}
	changes.PublishNotification(`{"scope":"incoming-list"}`)
	changes.Reset()
	changes.PublishNotification(`{"scope":"incoming-count"}`)
	reset := []DataChange{{Scope: "all"}}
	if got := takeDataChanges(t, sub); !slices.Equal(got, reset) {
		t.Fatalf("reconnect = %#v; want %#v", got, reset)
	}
}

func takeDataChanges(t *testing.T, sub *DataChangeSubscription) []DataChange {
	t.Helper()
	select {
	case <-sub.Wake():
		return sub.Drain()
	default:
		t.Fatal("no subscriber wake")
		return nil
	}
}
