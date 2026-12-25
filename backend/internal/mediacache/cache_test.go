package mediacache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

type memoryStore map[Key]Entry

func (m memoryStore) ReadMedia(_ context.Context, k Key) (Entry, bool, error) {
	e, ok := m[k]
	return e, ok, nil
}

func (m memoryStore) SaveMedia(_ context.Context, k Key, e Entry, _ time.Time) error {
	m[k] = e
	return nil
}

func (m memoryStore) ClaimDueMedia(_ context.Context, category, provider string, cutoff, _ time.Time) ([]byte, error) {
	for k, e := range m {
		if k.Category == category && k.Provider == provider && !e.CheckedAt.After(cutoff) {
			return e.Request, nil
		}
	}
	return nil, nil
}

func TestMediaCache(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(100, 0)
	store := memoryStore{}
	policy := domain.MediaPolicy{Covers: []string{"apple_music"}, ArtistImages: []string{"apple_music"}, RefreshHours: map[string]int{"apple_music": 1}}
	c := New(store, func(context.Context) (domain.MediaPolicy, error) { return policy, nil })
	c.now = func() time.Time { return now }
	calls := 0
	var failure error
	cover := Bind(c, "covers", "apple_music", func(_ context.Context, q string) (string, error) { calls++; return q + "-cover", failure })
	photo := Bind(c, "artist_images", "apple_music", func(_ context.Context, q string) (string, error) { return q + "-photo", nil })
	if _, err := cover(ctx, "1", domain.CacheOnly); !errors.Is(err, ErrMiss) || calls != 0 {
		t.Fatal(err, calls)
	}
	for _, mode := range []domain.CatalogMode{domain.Default, domain.Default, domain.ForceRefresh} {
		if got, err := cover(ctx, "1", mode); err != nil || got != "1-cover" {
			t.Fatal(got, err)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
	if _, err := photo(ctx, "1", domain.CacheOnly); !errors.Is(err, ErrMiss) {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	failure = errors.New("temporary")
	if err := c.sweep(ctx); !errors.Is(err, failure) || calls != 3 {
		t.Fatal(err, calls)
	}
	if got, err := cover(ctx, "1", domain.CacheOnly); err != nil || got != "1-cover" {
		t.Fatal(got, err)
	}
	failure = nil
	if err := c.sweep(ctx); err != nil || calls != 4 {
		t.Fatal(err, calls)
	}
	if err := c.sweep(ctx); err != nil || calls != 4 {
		t.Fatal(err, calls)
	}
	now = now.Add(time.Hour)
	policy.Covers = nil
	if err := c.sweep(ctx); err != nil || calls != 4 {
		t.Fatal(err, calls)
	}
	if _, err := cover(ctx, "1", domain.ForceRefresh); !errors.Is(err, ErrDisabled) || calls != 4 {
		t.Fatal(err, calls)
	}
	if got, err := photo(ctx, "1", domain.Default); err != nil || got != "1-photo" {
		t.Fatal(got, err)
	}
}

func TestMediaCacheForegroundPreemptsSweep(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(100, 0)
	c := New(memoryStore{}, func(context.Context) (domain.MediaPolicy, error) {
		return domain.MediaPolicy{Lyrics: []string{"lrclib"}, RefreshHours: map[string]int{"lrclib": 1}}, nil
	})
	c.now = func() time.Time { return now }
	var find func(context.Context, string, domain.CatalogMode) (string, error)
	find = Bind(c, "lyrics", "lrclib", func(request context.Context, key string) (string, error) {
		if request.Value(backgroundKey{}) != nil {
			// Simulate foreground admission while the background request is in flight.
			if _, err := find(ctx, key, domain.ForceRefresh); err != nil {
				t.Fatal(err)
			}
			return "late", nil
		}
		return now.String(), nil
	})
	if _, err := find(ctx, "track", domain.Default); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if err := c.sweep(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("background result: %v", err)
	}
	if got, err := find(ctx, "track", domain.CacheOnly); err != nil || got != now.String() {
		t.Fatalf("winner: %q, %v", got, err)
	}
}
