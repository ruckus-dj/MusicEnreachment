package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Fail dispatched requests with a transport timeout. TestNonDurableRetryBackoff
// covers HTTP retry delays with virtual time.
type discographyTransport func(http.ResponseWriter, int) error

func (serve discographyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	offset, err := strconv.Atoi(req.URL.Query().Get("offset"))
	if err != nil {
		return nil, err
	}
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	if err := serve(w, offset); err != nil {
		return nil, err
	}
	return w.Result(), nil
}

func newMusicBrainzFetch(t *testing.T, db *bun.DB, transport http.RoundTripper) (*ProviderFetchService, settings.MusicBrainzConfig, persistence.ProviderSource) {
	t.Helper()
	fetch := newMusicBrainzService(t, db, transport)
	ctx := t.Context()
	config, err := fetch.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := fetch.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	return fetch, config, source
}

func newMusicBrainzService(t *testing.T, db *bun.DB, transport http.RoundTripper) *ProviderFetchService {
	t.Helper()
	ctx := t.Context()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", MusicBrainzTestURL); err != nil {
		t.Fatal(err)
	}
	return NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil), persistence.NewProviderCacheRepository(db))
}

func TestDiscographyTTLExecutionPostgreSQL(t *testing.T) {
	t.Parallel()
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	var requests atomic.Int32
	var fail atomic.Bool
	fetch, config, source := newMusicBrainzFetch(t, db, discographyTransport(func(w http.ResponseWriter, _ int) error {
		requests.Add(1)
		if fail.Load() {
			return context.DeadlineExceeded
		}
		_, _ = fmt.Fprint(w, `{"release-count":0,"release-offset":0,"releases":[]}`)
		return nil
	}))
	registry := fetch.registry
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
	store := persistence.NewSettingsRepository(db)
	if err := store.Set(ctx, settings.MusicBrainzMetadataTTLHoursKey, fmt.Sprint(settings.DefaultMusicBrainzMetadataTTLHours+1)); err != nil {
		t.Fatal(err)
	}
	if err := fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, artist, nil, true); !errors.Is(err, ErrMusicBrainzMetadataFresh) {
		t.Fatalf("extended TTL result: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatal("extended TTL made an HTTP request")
	}
	if err := store.Set(ctx, settings.MusicBrainzMetadataTTLHoursKey, fmt.Sprint(settings.DefaultMusicBrainzMetadataTTLHours)); err != nil {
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
	if err := fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, artist, nil, true); !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) || requests.Load() != 3 {
		t.Fatalf("expected one failed refresh, requests=%d error=%v", requests.Load(), err)
	}
	var checked time.Time
	if err := db.NewRaw(`SELECT last_verified_at FROM provider_artist_discography WHERE provider_source_id=? AND artist_mbid=?`, source.ID, artist).Scan(ctx, &checked); err != nil {
		t.Fatal(err)
	}
	if !checked.Equal(old) {
		t.Fatalf("failed refresh changed accepted timestamp: %v", checked)
	}
	before := requests.Load()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://changed.invalid"); err != nil {
		t.Fatal(err)
	}
	if err := fetch.ensureArtistDiscographyForConfigTTL(ctx, config, source, artist, nil, true); err == nil {
		t.Fatal("expected stale configuration error")
	}
	if requests.Load() != before {
		t.Fatal("stale configuration made an HTTP request")
	}
}
