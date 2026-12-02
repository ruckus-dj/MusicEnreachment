package service

import (
	"encoding/json"
	"sync"

	"github.com/google/uuid"
)

const maxPendingDataIDsPerScope = 64

// DataChange identifies a local read model to revalidate, not its contents.
// An omitted ID invalidates all objects of that scope.
type DataChange struct {
	Scope string `json:"scope"`
	ID    string `json:"id,omitempty"`
}

// DataChanges fans out committed PostgreSQL changes to the shared HTTP stream.
// Slow clients get a bounded set of changes or a broader signal for the
// affected scope. They never block the database listener.
type DataChanges struct {
	mu       sync.Mutex
	watchers map[*DataChangeSubscription]struct{}
}

func NewDataChanges() *DataChanges {
	return &DataChanges{watchers: make(map[*DataChangeSubscription]struct{})}
}

// DataChangeSubscription belongs to one SSE handler: receive from Wake, then
// Drain the accumulated changes before waiting again.
type DataChangeSubscription struct {
	owner   *DataChanges
	wake    chan struct{}
	pending map[string]map[string]struct{}
	reset   bool
}

func (changes *DataChanges) Subscribe() *DataChangeSubscription {
	changes.mu.Lock()
	defer changes.mu.Unlock()
	sub := &DataChangeSubscription{
		owner: changes, wake: make(chan struct{}, 1),
		pending: make(map[string]map[string]struct{}),
	}
	changes.watchers[sub] = struct{}{}
	return sub
}

func (sub *DataChangeSubscription) Wake() <-chan struct{} {
	return sub.wake
}

// Drain takes the changes accumulated since the last read.
func (sub *DataChangeSubscription) Drain() []DataChange {
	sub.owner.mu.Lock()
	defer sub.owner.mu.Unlock()
	// A publish between receiving the wake and locking can queue an extra
	// wake. It is covered by this drain.
	select {
	case <-sub.wake:
	default:
	}
	if sub.reset {
		sub.reset = false
		return []DataChange{{Scope: "all"}}
	}
	changes := make([]DataChange, 0, len(sub.pending))
	for scope, ids := range sub.pending {
		if ids == nil {
			changes = append(changes, DataChange{Scope: scope})
			continue
		}
		for id := range ids {
			changes = append(changes, DataChange{Scope: scope, ID: id})
		}
	}
	clear(sub.pending)
	return changes
}

func (sub *DataChangeSubscription) Close() {
	sub.owner.mu.Lock()
	defer sub.owner.mu.Unlock()
	if _, subscribed := sub.owner.watchers[sub]; subscribed {
		delete(sub.owner.watchers, sub)
		close(sub.wake)
	}
}

// PublishNotification accepts only known scopes and canonical local IDs.
// Nothing from a raw notification is copied directly to the wire.
func (changes *DataChanges) PublishNotification(payload string) {
	var change DataChange
	if err := json.Unmarshal([]byte(payload), &change); err != nil {
		return
	}
	switch change.Scope {
	case "library-artist", "library-release", "incoming-group":
		if change.ID != "" {
			id, err := uuid.Parse(change.ID)
			if err != nil || id == uuid.Nil {
				return
			}
			change.ID = id.String()
		}
	case "library-list", "incoming-list", "incoming-count":
		if change.ID != "" {
			return
		}
	default:
		return
	}
	changes.publish(change)
}

// Reset closes the gap after the database listener (re)subscribes.
func (changes *DataChanges) Reset() {
	changes.publish(DataChange{Scope: "all"})
}

func (changes *DataChanges) publish(change DataChange) {
	changes.mu.Lock()
	defer changes.mu.Unlock()
	for sub := range changes.watchers {
		if sub.reset {
			continue
		}
		switch {
		case change.Scope == "all":
			clear(sub.pending)
			sub.reset = true
		case change.ID == "":
			sub.pending[change.Scope] = nil
		default:
			ids, exists := sub.pending[change.Scope]
			if exists && ids == nil {
				continue // A pending scope-wide change already covers this ID.
			}
			if !exists {
				ids = make(map[string]struct{})
				sub.pending[change.Scope] = ids
			}
			ids[change.ID] = struct{}{}
			if len(ids) > maxPendingDataIDsPerScope {
				sub.pending[change.Scope] = nil
			}
		}
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}
