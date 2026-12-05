package service

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

type providerFetchKey struct {
	sourceID              uuid.UUID
	configurationIdentity string
	cacheKey              string
}

type providerFetchGate struct {
	mu      sync.Mutex
	entries map[providerFetchKey]*providerFetchGateEntry
	pruneAt time.Time
}

type providerFetchGateEntry struct {
	permit           chan struct{}
	users            int
	unavailableUntil time.Time
}

// Durable TTL failures use the longer database cooldown. This short pause
// prevents concurrent cold consumers from serially repeating a failed request.
const providerFetchFailurePause = 5 * time.Second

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
	now := time.Now()
	if !g.pruneAt.After(now) {
		for key, entry := range g.entries {
			if entry.users == 0 && !entry.unavailableUntil.After(now) {
				delete(g.entries, key)
			}
		}
		g.pruneAt = now.Add(providerFetchFailurePause)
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
	if entry.users == 0 && !entry.unavailableUntil.After(time.Now()) {
		delete(g.entries, key)
	}
}

func (g *providerFetchGate) cooldownRemaining(key providerFetchKey) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry := g.entries[key]
	if entry == nil {
		return 0
	}
	return max(0, time.Until(entry.unavailableUntil))
}

func (g *providerFetchGate) pause(key providerFetchKey) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if entry := g.entries[key]; entry != nil {
		entry.unavailableUntil = time.Now().Add(providerFetchFailurePause)
	}
}
