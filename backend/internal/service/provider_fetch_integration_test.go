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
		Ticket: ticket, FetchedAt: time.Now(), Payload: []byte(`{"id":"` + id + `","title":"Old","relations":[]}`),
	}); err != nil {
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
