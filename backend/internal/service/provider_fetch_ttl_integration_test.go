package service

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestDiscographyTTLExecutionPostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	var requests atomic.Int32
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"release-count":0,"release-offset":0,"releases":[]}`)
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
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
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artist}
	if _, err := fetch.ensureCatalogDiscography(ctx, key, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	fetch.now = func() time.Time { return now }
	setChecked := func(checked time.Time) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET last_verified_at=? WHERE provider_source_id=? AND artist_mbid=?`, checked, source.ID, artist); err != nil {
			t.Fatal(err)
		}
	}
	ttl := time.Duration(settings.DefaultMusicBrainzMetadataTTLHours) * time.Hour
	setChecked(now.Add(-ttl).Add(time.Microsecond))
	if err := fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, artist, nil, true); !errors.Is(err, ErrMusicBrainzMetadataFresh) {
		t.Fatalf("fresh result: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatal("fresh discography made an HTTP request")
	}
	setChecked(now.Add(-ttl))
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES (?,?) ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`,
		settings.MusicBrainzMetadataTTLHoursKey, fmt.Sprint(settings.DefaultMusicBrainzMetadataTTLHours+1)); err != nil {
		t.Fatal(err)
	}
	if err := fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, artist, nil, true); !errors.Is(err, ErrMusicBrainzMetadataFresh) {
		t.Fatalf("extended TTL result: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatal("extended TTL made an HTTP request")
	}
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name=?`,
		fmt.Sprint(settings.DefaultMusicBrainzMetadataTTLHours), settings.MusicBrainzMetadataTTLHoursKey); err != nil {
		t.Fatal(err)
	}
	if err := fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, artist, nil, true); err != nil {
		t.Fatalf("boundary refresh: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("boundary requests = %d, want 2", requests.Load())
	}
	old := now.Add(-ttl - time.Hour)
	setChecked(old)
	fail.Store(true)
	if err := fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, artist, nil, true); err == nil {
		t.Fatal("expected provider failure")
	}
	var checked time.Time
	if err := db.NewRaw(`SELECT last_verified_at FROM provider_artist_discography WHERE provider_source_id=? AND artist_mbid=?`, source.ID, artist).Scan(ctx, &checked); err != nil {
		t.Fatal(err)
	}
	if !checked.Equal(old) {
		t.Fatalf("failed refresh changed accepted timestamp: %v", checked)
	}
	before := requests.Load()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL+"/changed"); err != nil {
		t.Fatal(err)
	}
	if err := fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, artist, nil, true); err == nil {
		t.Fatal("expected stale configuration error")
	}
	if requests.Load() != before {
		t.Fatal("stale configuration made an HTTP request")
	}
}
