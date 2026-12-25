// Package mediacache stores provider search results, never downloaded originals.
package mediacache

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

var (
	ErrMiss     = errors.New("media provider cache miss")
	ErrDisabled = errors.New("media provider disabled")
)

type Key struct {
	Category, Provider, Digest string
}

type Entry struct {
	Request, Response []byte
	CheckedAt         time.Time
}

type Store interface {
	ReadMedia(context.Context, Key) (Entry, bool, error)
	SaveMedia(context.Context, Key, Entry, time.Time) error
	ClaimDueMedia(context.Context, string, string, time.Time, time.Time) ([]byte, error)
}

type Policy func(context.Context) (domain.MediaPolicy, error)

type binding struct {
	category, provider string
	refresh            func(context.Context, []byte) error
}

type Cache struct {
	store      Store
	policy     Policy
	now        func() time.Time
	bindings   []binding
	next       int
	mu         sync.Mutex
	foreground int
	cancel     context.CancelFunc
}

func New(store Store, policy Policy) *Cache {
	return &Cache{store: store, policy: policy, now: time.Now}
}

func interval(policy domain.MediaPolicy, category, provider string) time.Duration {
	var order []string
	switch category {
	case "lyrics":
		order = policy.Lyrics
	case "covers":
		order = policy.Covers
	case "artist_images":
		order = policy.ArtistImages
	}
	if !slices.Contains(order, provider) {
		return 0
	}
	return time.Duration(policy.RefreshHours[provider]) * time.Hour
}

// Bind registers a replayable search at startup. Clients with different timeouts
// can share a cache key. The first client registered runs scheduled refreshes.
func Bind[Q, R any](cache *Cache, category, provider string, load func(context.Context, Q) (R, error)) func(context.Context, Q, domain.CatalogMode) (R, error) {
	lookup := func(ctx context.Context, q Q, mode domain.CatalogMode) (R, error) {
		var zero R
		raw, err := json.Marshal(q)
		if err != nil {
			return zero, err
		}
		key := Key{category, provider, fmt.Sprintf("%x", sha256.Sum256(raw))}
		result, err := cache.lookup(ctx, key, raw, mode, func() (any, error) { return load(ctx, q) })
		if err != nil {
			return zero, err
		}
		var value R
		if err := json.Unmarshal(result, &value); err != nil {
			return zero, err
		}
		return value, nil
	}
	if !slices.ContainsFunc(cache.bindings, func(b binding) bool { return b.category == category && b.provider == provider }) {
		cache.bindings = append(cache.bindings, binding{category, provider, func(ctx context.Context, raw []byte) error {
			var q Q
			if err := json.Unmarshal(raw, &q); err != nil {
				return err
			}
			// A foreground writer may have refreshed the entry after the claim.
			_, err := lookup(ctx, q, domain.Default)
			return err
		}})
	}
	return lookup
}

type backgroundKey struct{}

func (c *Cache) lookup(ctx context.Context, key Key, request []byte, mode domain.CatalogMode, load func() (any, error)) ([]byte, error) {
	if mode != domain.Default && mode != domain.CacheOnly && mode != domain.ForceRefresh {
		return nil, errors.New("invalid media cache mode")
	}
	if ctx.Value(backgroundKey{}) == nil && mode != domain.CacheOnly {
		c.mu.Lock()
		c.foreground++
		if c.cancel != nil {
			c.cancel()
		}
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.foreground--
			c.mu.Unlock()
		}()
	}
	previous, ok, err := c.store.ReadMedia(ctx, key)
	if err != nil {
		return nil, err
	}
	if mode == domain.CacheOnly {
		if !ok {
			return nil, ErrMiss
		}
		return previous.Response, nil
	}
	policy, err := c.policy(ctx)
	if err != nil {
		return nil, err
	}
	ttl := interval(policy, key.Category, key.Provider)
	if ttl <= 0 {
		return nil, ErrDisabled
	}
	if mode == domain.Default && ok && c.now().Before(previous.CheckedAt.Add(ttl)) {
		return previous.Response, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result, err := load()
	if err != nil {
		return nil, err
	}
	response, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry := Entry{request, response, c.now()}
	if err := c.store.SaveMedia(ctx, key, entry, previous.CheckedAt); err != nil {
		return nil, err
	}
	return response, nil
}

// Run spaces out background work. At most one object is requested per tick.
// A foreground request preempts the sweep even after admission.
func (c *Cache) Run(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.sweep(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrDisabled) {
				logger.WarnContext(ctx, "media provider background refresh failed", "error_type", fmt.Sprintf("%T", err))
			}
		}
	}
}

func (c *Cache) sweep(ctx context.Context) error {
	c.mu.Lock()
	if c.foreground != 0 {
		c.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, backgroundKey{}, true), time.Minute)
	c.cancel = cancel
	c.mu.Unlock()
	defer func() {
		cancel()
		c.mu.Lock()
		c.cancel = nil
		c.mu.Unlock()
	}()
	policy, err := c.policy(ctx)
	if err != nil {
		return err
	}
	now := c.now()
	for range c.bindings {
		b := c.bindings[c.next]
		c.next = (c.next + 1) % len(c.bindings)
		ttl := interval(policy, b.category, b.provider)
		if ttl <= 0 {
			continue
		}
		raw, err := c.store.ClaimDueMedia(ctx, b.category, b.provider, now.Add(-ttl), now)
		if err != nil {
			return err
		}
		if raw != nil {
			return b.refresh(ctx, raw)
		}
	}
	return nil
}
