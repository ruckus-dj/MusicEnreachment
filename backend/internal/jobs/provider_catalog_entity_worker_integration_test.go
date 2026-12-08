//go:build integration

package jobs

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCatalogEntityWorkerReplacesLegacyCachePostgreSQL(t *testing.T) {
	const id = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	for _, kind := range []string{"release", "recording"} {
		t.Run(kind, func(t *testing.T) {
			db := testpostgres.OpenMigrated(t)
			ctx := t.Context()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/ws/2/"+kind+"/"+id {
					t.Errorf("unexpected lookup path: %s", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				body := `{"id":"` + id + `","title":"New","artist-credit":[]`
				if kind == "release" {
					body += `,"media":[]`
				} else {
					body += `,"releases":[]`
				}
				_, _ = w.Write([]byte(body + `}`))
			}))
			defer server.Close()
			registry := settings.New(persistence.NewSettingsRepository(db), nil)
			if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
				t.Fatal(err)
			}
			config, err := registry.GetMusicBrainzConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cache := persistence.NewProviderCacheRepository(db)
			source, err := cache.ResolveMusicBrainzSource(ctx, persistence.NormalizeMusicBrainzEndpoint(musicbrainz.APIEndpoint(server.URL)), config.Identity)
			if err != nil {
				t.Fatal(err)
			}
			key := kind + "-lookup:" + id
			if _, err := cache.BeginRefresh(ctx, source.ID, key, config.Identity); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE provider_response_cache SET payload=?::jsonb, fetched_at=now()
				WHERE provider_source_id=? AND cache_key=?`, `{"id":"`+id+`","title":"Legacy"}`, source.ID, key); err != nil {
				t.Fatal(err)
			}
			fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
			worker := NewProviderCatalogEntityWorker(fetch)
			args := persistence.MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: config.Identity, EntityKind: kind, MBID: id}
			wrong := args
			wrong.SourceID = uuid.New()
			if err := worker.Work(ctx, &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: wrong}); !errors.Is(err, service.ErrCatalogEntityStale) {
				t.Fatalf("wrong source error = %v", err)
			}
			if calls.Load() != 0 {
				t.Fatal("wrong source performed HTTP")
			}
			if err := worker.Work(ctx, &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: args}); err != nil {
				t.Fatal(err)
			}
			ready, err := cache.MusicBrainzCatalogEntityReady(ctx, source.ID, config.Identity, kind, id)
			if err != nil || !ready || calls.Load() != 1 {
				t.Fatalf("ready=%v calls=%d err=%v", ready, calls.Load(), err)
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, source.ID, key); err != nil {
				t.Fatal(err)
			}
			if err := worker.Work(ctx, &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: args}); err != nil || calls.Load() != 1 {
				t.Fatalf("repeat calls=%d err=%v", calls.Load(), err)
			}
		})
	}
}
