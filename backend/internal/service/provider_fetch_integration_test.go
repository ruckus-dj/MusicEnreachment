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
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
)

type failingArtistCardInserter struct{}

func (failingArtistCardInserter) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errors.New("queue unavailable")
}

func TestArtistDiscographySurvivesCardEnqueueFailurePostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigrated(t)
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
	for range 2 {
		if err := fetch.EnsureArtistDiscography(ctx, artist); err != nil {
			t.Fatalf("discography failed after card enqueue error: %v", err)
		}
	}
	if browseCalls.Load() != 1 {
		t.Fatalf("browse requests = %d, want one", browseCalls.Load())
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
	before, err := service.CachedResponse(ctx, "release-lookup:"+id)
	if err != nil {
		t.Fatal(err)
	}
	var beforeEntities, beforeEvents int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM provider_source_entity),
		(SELECT count(*) FROM publication_reconciliation_event)`).Scan(ctx, &beforeEntities, &beforeEvents); err != nil {
		t.Fatal(err)
	}
	if _, err := service.LookupReleaseURLRelations(ctx, id); err != nil {
		t.Fatal(err)
	}
	var afterEntities, afterEvents int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM provider_source_entity),
		(SELECT count(*) FROM publication_reconciliation_event)`).Scan(ctx, &afterEntities, &afterEvents); err != nil {
		t.Fatal(err)
	}
	if afterEntities != beforeEntities || afterEvents != beforeEvents {
		t.Fatalf("artwork lookup wrote provider graph or reconciliation: entities %d→%d events %d→%d",
			beforeEntities, afterEntities, beforeEvents, afterEvents)
	}
	after, err := service.CachedResponse(ctx, "release-lookup:"+id)
	if err != nil || after == nil || string(before.Payload) != string(after.Payload) {
		t.Fatalf("artwork lookup changed cached provider response: before=%+v after=%+v err=%v", before, after, err)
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
	if calls.Load() != 2 {
		t.Fatalf("standard response was not reused: %d calls", calls.Load())
	}
	populated.Store(true)
	if _, err := service.LookupRelease(ctx, id); err != nil {
		t.Fatal(err)
	}
	artwork, err = service.CachedResponse(ctx, "release-url-lookup-v1:"+id)
	if err != nil || artwork == nil || strings.Contains(string(artwork.Payload), `"title"`) ||
		!strings.Contains(string(artwork.Payload), "https://example.org/album") {
		t.Fatalf("populated artwork projection = %+v, %v", artwork, err)
	}
	relations, err := service.LookupReleaseURLRelations(ctx, id)
	if err != nil || len(relations) != 1 || relations[0].URL != "https://example.org/album" || calls.Load() != 3 {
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
		fetched                   time.Time
		tracks, credits           int
	}
	read := func() snapshot {
		t.Helper()
		var s snapshot
		err := db.NewRaw(`SELECT c.payload::text,c.fetched_at,e.fields::text,e.field_evidence::text,
			(SELECT count(*) FROM provider_source_release_track),
			(SELECT count(*) FROM provider_source_release_artist_credit)
			FROM provider_response_cache c JOIN provider_source_entity e
			  ON e.provider_source_id=c.provider_source_id AND e.entity_kind='release' AND e.provider_key=?
			WHERE c.cache_key=?`, id, "release-lookup:"+id).
			Scan(ctx, &s.payload, &s.fetched, &s.fields, &s.evidence, &s.tracks, &s.credits)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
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
