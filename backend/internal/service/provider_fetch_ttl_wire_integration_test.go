//go:build integration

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
		changes := []string{"ttl", "success", "configuration"}
		if kind == "artist_discography" {
			changes = append(changes, "last target removed")
		}
		for _, change := range changes {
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
				var removeTarget func(int)
				if change == "last target removed" {
					exec := func(query string, args ...any) {
						t.Helper()
						if _, err := db.ExecContext(ctx, query, args...); err != nil {
							t.Fatal(err)
						}
					}
					artist, providerArtist := uuid.New(), uuid.New()
					exec(`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, artist)
					exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Artist')`, providerArtist, source.ProviderID, id)
					exec(testpostgres.ManualBindingSQL("artist", 1), source.ProviderID, providerArtist, artist)
					positions := []uuid.UUID{uuid.New(), uuid.New()}
					for _, position := range positions {
						release, edition, track := uuid.New(), uuid.New(), uuid.New()
						exec(`INSERT INTO local_release(id,title) VALUES (?,'Album')`, release)
						exec(`INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?)`, release, artist)
						exec(`INSERT INTO local_track(id,title) VALUES (?,'Song')`, track)
						exec(`INSERT INTO release_medium(release_id,medium) VALUES (?,0)`, release)
						exec(`INSERT INTO release_track(id,release_id,track_id,medium,position) VALUES (?,?,?,0,0)`, position, release, track)
						exec(`INSERT INTO provider_release(id,provider_id,provider_key,title)
							SELECT ?,id,?,'Album' FROM provider WHERE code='local'`, edition, edition.String())
						exec(testpostgres.BindingSQL("release", `SELECT id,?::uuid,?::uuid,'manual',NULL FROM provider WHERE code='local'`), edition, release)
						exec(`INSERT INTO metadata_edition(release_id,provider_id,provider_release_id,pinned,admitted)
							SELECT ?,id,?,true,false FROM provider WHERE code='local'`, release, edition)
						exec(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,
							epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
							SELECT source_sha256,id,?,output_epoch,?,?, '{}','{}','{}','{}',1,now()
							FROM fixture_probe CROSS JOIN publication_namespace_state`, position, uuid.New(), position.String()+".flac")
					}
					removeTarget = func(i int) { exec(`DELETE FROM track_publication WHERE position_id=?`, positions[i]) }
				} else if kind == "release" {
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
				wantCalls := int32(1)
				switch change {
				case "last target removed":
					wantCalls = 0
					removeTarget(0)
					if err := fetch.checkMusicBrainzTTLBeforeWire(ctx, config, source, kind, id); err != nil {
						t.Fatalf("remaining CURRENT lost its initial traversal: %v", err)
					}
					removeTarget(1)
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
				if calls := requests.Load() - before; calls != wantCalls {
					t.Fatalf("requests = %d, want %d", calls, wantCalls)
				}
			})
		}
	}
}
