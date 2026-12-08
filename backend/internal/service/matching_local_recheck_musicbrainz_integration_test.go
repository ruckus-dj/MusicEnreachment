//go:build integration

package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLocalArtistlessCanonicalLookupReusePostgreSQL(t *testing.T) {
	const release = "10000000-0000-4000-8000-000000000001"
	const recording = "10000000-0000-4000-8000-000000000002"
	const track = "10000000-0000-4000-8000-000000000003"
	var lookups atomic.Int32
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/release/"+release) {
			lookups.Add(1)
			fmt.Fprintf(w, `{"id":"%s","title":"Album","artist-credit":[],"media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"%s","title":"Song","number":"1","position":1,"recording":{"id":"%s","title":"Song"}}]}]}`, release, track, recording)
			return
		}
		if strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/release") {
			fmt.Fprintf(w, `{"created":"2026-01-01T00:00:00Z","count":1,"offset":0,"releases":[{"id":"%s","title":"misleading discovery title","score":99}]}`, release)
			return
		}
		if strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/recording") {
			fmt.Fprint(w, `{"created":"2026-01-01T00:00:00Z","count":0,"offset":0,"recordings":[]}`)
			return
		}
		t.Errorf("unexpected provider request: %s", r.URL)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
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
	fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	scope := &matchingLocalRecheckProviderScope{Config: config, Source: source}
	analysis := uuid.New()
	captures := []persistence.IncomingGroupingCapture{{
		VariantID: uuid.New(), WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(),
		RelativePath: "album/song.flac", CaptureAnalysisID: &analysis, Ready: true,
		Tags: []byte(`{"ALBUM":["Album"]}`),
	}}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		result, err := fetch.retrieveArtistlessLocalRecheck(ctx, captures, members, 1, scope)
		if err != nil {
			t.Fatalf("retrieval %d: %v", i, err)
		}
		if len(result.Evidence) != 1 || result.Evidence[0].CanonicalDependencies == nil {
			t.Fatalf("retrieval %d lacks canonical dependency evidence: %+v", i, result)
		}
		if len(result.Evidence[0].CanonicalDependencies.Entities) == 0 {
			t.Fatalf("retrieval %d lacks candidate dependency", i)
		}
	}
	captures[0].Tags = []byte(`{"ALBUM":["Album"],"TITLE":["Unrelated"]}`)
	members, err = MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		t.Fatal(err)
	}
	exhausted, err := fetch.retrieveArtistlessLocalRecheck(ctx, captures, members, 1, scope)
	if err != nil {
		t.Fatal(err)
	}
	if !exhausted.NoResult || len(exhausted.Evidence) != 3 || exhausted.Evidence[0].CanonicalDependencies == nil ||
		len(exhausted.Evidence[0].CanonicalDependencies.Entities) == 0 {
		t.Fatalf("exhausted stages lost their canonical dependencies: %+v", exhausted)
	}
	continuation := matchingLocalRecheckRetrievalResult(exhausted)
	continuation.Owner = &MatchingLocalRecheckContinuationOwner{RecheckID: uuid.New(), Due: time.Now()}
	requestCount := requests.Load()
	_, err = fetch.ResumeMatchingLocalRecheckMusicBrainz(ctx, persistence.AutomaticFallbackProviderSource{
		ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
	}, continuation)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if requests.Load() != requestCount {
		t.Fatal("resume made a provider request")
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("direct lookups = %d, want one across both retrievals", got)
	}
}
