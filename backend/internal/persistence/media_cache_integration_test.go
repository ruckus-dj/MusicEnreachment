//go:build integration

package persistence_test

import (
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/mediacache"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// PostgreSQL owns the atomic refresh reservation and conflict predicate.
func TestMediaCacheReservationAndLateWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := persistence.NewProviderCacheRepository(testpostgres.OpenMigrated(t))
	key := mediacache.Key{Category: "covers", Provider: "caa", Digest: "synthetic"}
	now := time.Unix(100000, 0).UTC()
	e := mediacache.Entry{Request: []byte(`"id"`), Response: []byte(`[]`), CheckedAt: now}
	if err := repo.SaveMedia(ctx, key, e, time.Time{}); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		raw, err := repo.ClaimDueMedia(ctx, key.Category, key.Provider, now, now)
		if err != nil || i == 0 && string(raw) != string(e.Request) || i == 1 && raw != nil {
			t.Fatalf("claim %d = %s, %v", i, raw, err)
		}
	}
	fresh := e
	fresh.CheckedAt = now.Add(time.Minute)
	fresh.Response = []byte(`["new"]`)
	if err := repo.SaveMedia(ctx, key, fresh, now); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveMedia(ctx, key, e, now); err != nil {
		t.Fatal(err)
	}
	got, ok, err := repo.ReadMedia(ctx, key)
	if err != nil || !ok || !got.CheckedAt.Equal(fresh.CheckedAt) || string(got.Response) != string(fresh.Response) {
		t.Fatalf("late response: %+v %v", got, err)
	}
}
