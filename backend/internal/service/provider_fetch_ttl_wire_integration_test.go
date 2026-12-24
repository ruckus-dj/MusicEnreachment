package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzTTLPreWireWaitPostgreSQL(t *testing.T) {
	t.Parallel()
	// The governed client holds its only permit until the HTTP response body closes.
	// Each sequential case changes persisted settings or freshness while waiting.
	db := testpostgres.OpenMigrated(t)
	store := persistence.NewSettingsRepository(db)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			_, _ = fmt.Fprint(w, "hold")
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if _, id, ok := strings.Cut(r.URL.Path, "/ws/2/release/"); ok && id != "" {
			_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Fixture","media":[]}`, id)
		} else {
			_, _ = fmt.Fprint(w, `{"release-count":0,"release-offset":0,"releases":[]}`)
		}
	}))
	defer server.Close()

	for _, kind := range []string{"release", "artist_discography"} {
		for _, change := range []string{"ttl", "success", "configuration"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				id := uuid.NewString()
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				before := requests.Load()
				if err := store.Set(ctx, settings.MusicBrainzMetadataTTLHoursKey, fmt.Sprint(settings.DefaultMusicBrainzMetadataTTLHours)); err != nil {
					t.Fatal(err)
				}
				registry := settings.New(store, nil)
				if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL+"/"+id); err != nil {
					t.Fatal(err)
				}
				cache := persistence.NewProviderCacheRepository(db)
				fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
				config, err := registry.GetMusicBrainzConfig(ctx)
				if err != nil {
					t.Fatal(err)
				}
				source, err := cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
				if err != nil {
					t.Fatal(err)
				}
				if kind == "release" {
					if _, err := fetch.LookupRelease(ctx, id); err != nil {
						t.Fatal(err)
					}
				} else {
					key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: id}
					if _, err := fetch.ensureCatalogDiscography(ctx, key, false); err != nil {
						t.Fatal(err)
					}
				}
				now := time.Now().UTC()
				fetch.now = func() time.Time { return now }
				ttl := time.Duration(settings.DefaultMusicBrainzMetadataTTLHours) * time.Hour
				setChecked := func(checked time.Time) {
					t.Helper()
					query := `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`
					if kind == "artist_discography" {
						query = `UPDATE provider_artist_discography SET last_verified_at=? WHERE provider_source_id=? AND artist_mbid=?`
					}
					if _, err := db.ExecContext(ctx, query, checked, source.ID, id); err != nil {
						t.Fatal(err)
					}
				}
				setChecked(now.Add(-ttl - time.Minute))
				pool := providerpool.New(1, 0)
				client := musicbrainz.NewCatalogHTTPClient(nil, pool, nil)
				held, err := client.Get(server.URL + "/hold")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = held.Body.Close() }()
				fetch.factory = NewProviderFactory(registry, nil, nil, client, nil)
				result := make(chan error, 1)
				go func() {
					if kind == "artist_discography" {
						result <- fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, id, nil, true)
						return
					}
					provider, err := fetch.factory.MusicBrainzForConfig(ctx, config)
					if err == nil {
						wireCtx := musicbrainz.WithPreWireCheck(ctx, func(ctx context.Context) error {
							return fetch.checkMusicBrainzTTLBeforeWire(ctx, config, source, kind, id)
						})
						_, err = provider.LookupRelease(wireCtx, id)
					}
					result <- err
				}()
				for {
					_, _, waiting := pool.Usage()
					if waiting > 0 {
						break
					}
					select {
					case err := <-result:
						t.Fatalf("request did not wait for transport permit: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-time.After(time.Millisecond):
					}
				}
				switch change {
				case "ttl":
					err = store.Set(ctx, settings.MusicBrainzMetadataTTLHoursKey, fmt.Sprint(settings.DefaultMusicBrainzMetadataTTLHours+1))
				case "success":
					setChecked(now)
				case "configuration":
					err = registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL+"/changed")
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := held.Body.Close(); err != nil {
					t.Fatal(err)
				}
				err = <-result
				if change == "configuration" {
					if err == nil || errors.Is(err, ErrMusicBrainzMetadataFresh) {
						t.Fatalf("stale configuration: %v", err)
					}
				} else if !errors.Is(err, ErrMusicBrainzMetadataFresh) {
					t.Fatalf("fresh pre-wire result: %v", err)
				}
				if calls := requests.Load() - before; calls != 1 {
					t.Fatalf("requests = %d, want initial request only", calls)
				}
			})
		}
	}
}
