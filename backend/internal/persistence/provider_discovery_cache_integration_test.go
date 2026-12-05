//go:build integration

package persistence_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMusicBrainzDiscoveryRejectsSharedCacheWrites(t *testing.T) {
	t.Parallel()
	f := newM014Fixture(t)
	ctx := t.Context()
	for _, key := range []string{"artist-search:x", "release-search:x", "recording-search:x", "artist-release-browse:x"} {
		t.Run(key, func(t *testing.T) {
			if _, err := f.cache.BeginRefresh(ctx, f.source.ID, key, "m014"); err == nil {
				t.Fatal("shared discovery reservation accepted")
			}
			// A ticket reserved before this guard must not bypass the write fence.
			if _, err := f.db.ExecContext(ctx, `INSERT INTO provider_response_cache
				(provider_source_id,provider_id,cache_key,generation,fetch_order,payload,fetched_at)
				VALUES (?,?,?,1,1,'{"old":true}',now())`, f.source.ID, f.source.ProviderID, key); err != nil {
				t.Fatal(err)
			}
			ticket := persistence.ProviderRefreshTicket{ProviderSourceID: f.source.ID, ProviderID: f.source.ProviderID, ConfigurationIdentity: "m014", CacheKey: key, Generation: 1, FetchOrder: 1}
			if err := f.cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: []byte(`{"new":true}`)}); err == nil {
				t.Fatal("shared discovery write accepted")
			}
			var old bool
			if err := f.db.NewRaw(`SELECT payload='{"old":true}'::jsonb FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, f.source.ID, key).Scan(ctx, &old); err != nil || !old {
				t.Fatalf("existing cached payload changed: old=%v err=%v", old, err)
			}
		})
	}
	provider := persistence.Provider{ID: uuid.New(), Code: "other"}
	if err := f.cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "other", Endpoint: "https://example.test", ConfigurationIdentity: "m014"}
	if err := f.cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	ticket, err := f.cache.BeginRefresh(ctx, source.ID, "artist-search:x", "m014")
	if err != nil {
		t.Fatalf("non-MusicBrainz reservation: %v", err)
	}
	if err := f.cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: []byte(`{"other":true}`)}); err != nil {
		t.Fatalf("non-MusicBrainz cache write: %v", err)
	}
}
