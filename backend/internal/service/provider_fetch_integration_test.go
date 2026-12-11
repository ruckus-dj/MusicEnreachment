//go:build integration

package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type failingArtistCardInserter struct{}

func TestArtistCardWaiterReusesConcurrentLookupPostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started, unblock := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-unblock
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + artist + `","name":"Artist","sort-name":"Artist","genres":[]}`))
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
	lookupDone, cardDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := fetchProviderResponsePinned(fetch, ctx, config, source, "artist-lookup:"+artist,
			func(provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
				result, err := provider.LookupArtist(ctx, artist)
				if err != nil {
					return result, persistence.ProviderGraph{}, nil, "", err
				}
				graph, err := NormalizeMusicBrainzArtistLookup(result)
				return result, graph, result.Raw, "", err
			})
		lookupDone <- err
	}()
	select {
	case <-started:
	case err := <-lookupDone:
		t.Fatalf("lookup did not start: %v", err)
	case <-ctx.Done():
		t.Fatal("lookup did not start")
	}
	go func() { cardDone <- fetch.ensureArtistCardForConfig(ctx, config, source, artist) }()
	key := providerFetchKey{source.ID, config.Identity, "artist-lookup:" + artist}
	for {
		fetch.fetchGate.mu.Lock()
		entry := fetch.fetchGate.entries[key]
		waiting := entry != nil && entry.users == 2
		fetch.fetchGate.mu.Unlock()
		if waiting {
			break
		}
		select {
		case <-ctx.Done():
			close(unblock)
			t.Fatal("artist card did not join the lookup gate")
		case <-time.After(time.Millisecond):
		}
	}
	close(unblock)
	if err := <-lookupDone; err != nil {
		t.Fatal(err)
	}
	if err := <-cardDone; err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.LookupArtistURLRelationsForConfig(ctx, config, artist); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL+"/changed"); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.LookupArtistURLRelationsForConfig(ctx, config, artist); err == nil {
		t.Fatal("artist relations read accepted an obsolete provider configuration")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("artist requests = %d, want 1", got)
	}
}

func expireReleaseCard(t *testing.T, db *bun.DB, id string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `UPDATE provider_source_entity
		SET last_successful_check_at=clock_timestamp()-interval '100 days'
		WHERE entity_kind='release' AND provider_key=?`, id); err != nil {
		t.Fatal(err)
	}
}

func TestColdMusicBrainzLookupPausesAfterOutagePostgreSQL(t *testing.T) {
	const id = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "temporary", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), persistence.NewProviderCacheRepository(db))
	if _, err := fetch.LookupRelease(ctx, id); !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		t.Fatalf("first cold lookup: %v", err)
	}
	first := calls.Load()
	if first == 0 {
		t.Fatal("first lookup did not reach provider")
	}
	if _, err := fetch.LookupRelease(ctx, id); !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		t.Fatalf("lookup during outage pause: %v", err)
	}
	if second := calls.Load(); second != first {
		t.Fatalf("lookup during outage pause reached provider: %d → %d", first, second)
	}
}

func (failingArtistCardInserter) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errors.New("queue unavailable")
}

func TestArtistDiscographyCompletionRollsBackOnCardEnqueueFailurePostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	var browseCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/artist/") {
			t.Error("artist lookup must not run inline")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		browseCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"release-count":0,"release-offset":0,"releases":[]}`))
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache).
		WithDurableOperations(nil, failingArtistCardInserter{})
	if err := fetch.EnsureArtistDiscography(ctx, artist); err == nil || !strings.Contains(err.Error(), "queue unavailable") {
		t.Fatalf("failed card enqueue must fail discography completion: %v", err)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artist}
	if snapshot, err := cache.ReadArtistDiscography(ctx, key); err != nil || snapshot != nil {
		t.Fatalf("completion survived a failed enqueue: %v, %v", snapshot, err)
	}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	fetch.WithDurableOperations(nil, client)
	for range 2 {
		if err := fetch.EnsureArtistDiscography(ctx, artist); err != nil {
			t.Fatalf("retry discography completion with working queue: %v", err)
		}
	}
	if snapshot, err := cache.ReadArtistDiscography(ctx, key); err != nil || snapshot == nil {
		t.Fatalf("successful retry did not persist completion: %v, %v", snapshot, err)
	}
	var queued int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'artist_mbid'=?`,
		(persistence.MusicBrainzArtistCardArgs{}).Kind(), artist).Scan(ctx, &queued); err != nil || queued != 1 {
		t.Fatalf("successful retry must commit one card delivery: count=%d, error=%v", queued, err)
	}
	if browseCalls.Load() != 2 {
		t.Fatalf("browse requests = %d, want one failed completion and one successful retry", browseCalls.Load())
	}
}

func TestArtworkLookupUsesOnlyVersionedAcceptedResponsePostgreSQL(t *testing.T) {
	const id = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	var calls atomic.Int32
	var populated atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if populated.Load() {
			_, _ = w.Write([]byte(`{"id":"` + id + `","title":"Album","media":[],"relations":[{"type":"streaming","url":{"resource":"https://example.org/album"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + id + `","title":"Album","media":[],"relations":[]}`))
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
	source, err := cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+id, config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now(), Payload: []byte(`{"id":"` + id + `","title":"Old","media":[],"relations":[]}`),
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a cache entry written by an older version before lookup admission.
	if _, err := db.ExecContext(ctx, `UPDATE provider_response_cache SET payload=?::jsonb WHERE provider_source_id=? AND cache_key=?`,
		`{"id":"`+id+`","title":"Old","relations":[]}`, source.ID, "release-lookup:"+id); err != nil {
		t.Fatal(err)
	}
	service := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	if _, err := service.LookupReleaseURLRelations(ctx, id); err != nil {
		t.Fatal(err)
	}
	after, err := service.CachedResponse(ctx, "release-lookup:"+id)
	if err != nil || after == nil || musicbrainz.ValidateLookupPayload("release", id, after.Payload) != nil {
		t.Fatalf("artwork fallback did not accept a standard release response: after=%+v err=%v", after, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("legacy response unexpectedly reused: %d calls", calls.Load())
	}
	if _, err := service.LookupRelease(ctx, id); err != nil {
		t.Fatal(err)
	}
	artwork, err := service.CachedResponse(ctx, "release-url-lookup-v1:"+id)
	if err != nil || artwork == nil || string(artwork.Payload) != `{"relations": []}` {
		t.Fatalf("artwork projection = %+v, %v", artwork, err)
	}
	if _, err := service.LookupReleaseURLRelations(ctx, id); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("standard response was not reused: %d calls", calls.Load())
	}
	populated.Store(true)
	if _, err := service.LookupRelease(ctx, id); err != nil || calls.Load() != 1 {
		t.Fatalf("fresh direct lookup should be reusable: calls=%d err=%v", calls.Load(), err)
	}
	expireReleaseCard(t, db, id)
	if _, err := service.LookupRelease(ctx, id); err != nil {
		t.Fatal(err)
	}
	artwork, err = service.CachedResponse(ctx, "release-url-lookup-v1:"+id)
	if err != nil || artwork == nil || strings.Contains(string(artwork.Payload), `"title"`) ||
		!strings.Contains(string(artwork.Payload), "https://example.org/album") {
		t.Fatalf("populated artwork projection = %+v, %v", artwork, err)
	}
	relations, err := service.LookupReleaseURLRelations(ctx, id)
	if err != nil || len(relations) != 1 || relations[0].URL != "https://example.org/album" || calls.Load() != 2 {
		t.Fatalf("reused artwork relations = %+v, calls=%d, err=%v", relations, calls.Load(), err)
	}
}

func TestReleaseRefreshRejectsIncompleteWithoutChangingAcceptedProjectionPostgreSQL(t *testing.T) {
	const id = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const other = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const recording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const track = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	body := `{"id":"` + id + `","title":"Album","artist-credit":[{"name":"Artist","joinphrase":"","artist":{"id":"` + artist + `","name":"Artist"}}],"media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"` + track + `","title":"Song","number":"1","position":1,"recording":{"id":"` + recording + `","title":"Song"}}]}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	if _, err := fetch.LookupRelease(ctx, id); err != nil {
		t.Fatal(err)
	}
	type snapshot struct {
		payload, fields, evidence string
		fetched, checked          time.Time
		tracks, credits           int
	}
	read := func() snapshot {
		t.Helper()
		var s snapshot
		err := db.NewRaw(`SELECT c.payload::text,c.fetched_at,e.last_successful_check_at,e.fields::text,e.field_evidence::text,
			(SELECT count(*) FROM provider_source_release_track),
			(SELECT count(*) FROM provider_source_release_artist_credit)
			FROM provider_response_cache c JOIN provider_source_entity e
			  ON e.provider_source_id=c.provider_source_id AND e.entity_kind='release' AND e.provider_key=?
			WHERE c.cache_key=?`, id, "release-lookup:"+id).
			Scan(ctx, &s.payload, &s.fetched, &s.checked, &s.fields, &s.evidence, &s.tracks, &s.credits)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	expireReleaseCard(t, db, id)
	before := read()
	if before.tracks != 1 || before.credits != 1 {
		t.Fatalf("seed edges = %+v", before)
	}
	for _, invalid := range []string{
		`{"id":"` + id + `","title":"Album","media":[{"track-count":1}]}`,
		`{"id":"` + other + `","title":"Album","media":[]}`,
	} {
		body = invalid
		if _, err := fetch.LookupRelease(ctx, id); err == nil {
			t.Fatalf("invalid refresh accepted: %s", invalid)
		}
		if after := read(); after != before {
			t.Fatalf("invalid refresh changed accepted state: before=%+v after=%+v", before, after)
		}
	}
	body = `{"id":"` + id + `","title":"Album","artist-credit":[],"media":[]}`
	if _, err := fetch.LookupRelease(ctx, id); err != nil {
		t.Fatal(err)
	}
	after := read()
	if after.tracks != 0 || after.credits != 0 || !strings.Contains(after.fields, `"normalized_tracks": []`) ||
		!strings.Contains(after.fields, `"normalized_artist_credits": []`) {
		t.Fatalf("valid clear did not update fields and edges: %+v", after)
	}
}
