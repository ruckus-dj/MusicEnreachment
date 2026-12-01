package service

import (
	"context"
	"sync"

	"github.com/google/uuid"
)

type providerFetchKey struct {
	sourceID uuid.UUID
	cacheKey string
}

type providerFetchGate struct {
	mu      sync.Mutex
	entries map[providerFetchKey]*providerFetchGateEntry
}

type providerFetchGateEntry struct {
	permit chan struct{}
	users  int
}

// acquire allows independent cache keys to fetch concurrently without
// superseding another in-flight reply to the exact same key. The DB generation
// fence still protects cache writes from obsolete configuration or deliveries.
func (g *providerFetchGate) acquire(ctx context.Context, key providerFetchKey) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.entries == nil {
		g.entries = make(map[providerFetchKey]*providerFetchGateEntry)
	}
	entry := g.entries[key]
	if entry == nil {
		entry = &providerFetchGateEntry{permit: make(chan struct{}, 1)}
		g.entries[key] = entry
	}
	entry.users++
	g.mu.Unlock()

	select {
	case <-ctx.Done():
		g.drop(key, entry)
		return nil, ctx.Err()
	case entry.permit <- struct{}{}:
	}
	release := func() {
		<-entry.permit
		g.drop(key, entry)
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (g *providerFetchGate) drop(key providerFetchKey, entry *providerFetchGateEntry) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry.users--
	if entry.users == 0 {
		delete(g.entries, key)
	}
}
