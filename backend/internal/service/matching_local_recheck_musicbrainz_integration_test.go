//go:build integration

package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func testLocalReleaseIDFallbackUsesDirectLookupPostgreSQL(t *testing.T) {
	const known = "10000000-0000-4000-8000-000000000001"
	const missing = "10000000-0000-4000-8000-000000000002"
	const recording = "10000000-0000-4000-8000-000000000003"
	const track = "10000000-0000-4000-8000-000000000004"
	var lookupHits, lookupMisses, albumSearches, recordingSearches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/ws/2/release/" + known:
			lookupHits.Add(1)
			if r.URL.Query().Get("query") != "" || r.URL.Query().Get("limit") != "" || r.URL.Query().Get("offset") != "" {
				t.Errorf("direct lookup unexpectedly used search parameters: %s", r.URL)
			}
			fmt.Fprintf(w, `{"id":"%s","title":"Album","artist-credit":[],"media":[{"position":4,"track-count":1,"track-offset":0,"tracks":[{"id":"%s","title":"Song","number":"1","position":1,"recording":{"id":"%s","title":"Song"}}]}]}`, known, track, recording)
		case "/ws/2/release/" + missing:
			lookupMisses.Add(1)
			http.NotFound(w, r)
		case "/ws/2/recording/" + recording:
			fmt.Fprintf(w, `{"id":"%s","title":"Song","artist-credit":[],"releases":[]}`, recording)
		case "/ws/2/release":
			albumSearches.Add(1)
			fmt.Fprintf(w, `{"created":"2026-01-01T00:00:00Z","count":1,"offset":0,"releases":[{"id":"%s","title":"Album"}]}`, known)
		case "/ws/2/recording":
			recordingSearches.Add(1)
			fmt.Fprint(w, `{"created":"2026-01-01T00:00:00Z","count":0,"offset":0,"recordings":[]}`)
		default:
			t.Errorf("unexpected provider request: %s", r.URL)
			http.Error(w, "unexpected request", http.StatusInternalServerError)
		}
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
	scope := &mbcatalog.Scope{Config: config, Source: source}
	for _, test := range []struct {
		name        string
		id          string
		wantSearch  int32
		wantMissing int32
	}{
		{name: "accepted edition still proceeds through every search", id: known, wantSearch: 1},
		{name: "not found proceeds through every search", id: missing, wantSearch: 2, wantMissing: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			analysis := uuid.New()
			captures := []persistence.IncomingGroupingCapture{{
				VariantID: &domain.MediaVariantID{1}, WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(),
				RelativePath: "album/song.flac", CaptureAnalysisID: &analysis, Ready: true, ProbeResult: []byte(matchingAudioProbe), Fingerprint: new("fp"),
				Tags: []byte(fmt.Sprintf(`{"RELEASEMBID":[%q],"ALBUM":["Album"],"TITLE":["Song"],"TRACKNUMBER":["1"]}`, test.id)),
			}}
			members, err := MatchingLayoutRetrievalMembers(captures)
			if err != nil {
				t.Fatal(err)
			}
			result, err := fetch.musicBrainzCatalog(scope).Candidates(ctx, members, domain.Default)
			if err != nil || result.NoResult || len(result.Shortlist) != 1 || result.Shortlist[0] != known {
				t.Fatalf("direct release retrieval: result=%+v err=%v", result, err)
			}
			checkMusicBrainzPositions(t, "live", source.ProviderID, result, new(1))
			if len(result.AlbumFirst) != 3 || result.AlbumFirst[0].Key != "release-lookup:"+test.id ||
				len(result.Evidence) != 1 || len(result.Evidence[0].QueryKeys) != 2 {
				t.Fatalf("direct lookup receipts are missing or out of order: %+v", result.AlbumFirst)
			}
			if lookupHits.Load() != 1 || lookupMisses.Load() != test.wantMissing ||
				albumSearches.Load() != test.wantSearch || recordingSearches.Load() != test.wantSearch {
				t.Fatalf("HTTP counts: hits=%d misses=%d albums=%d recordings=%d",
					lookupHits.Load(), lookupMisses.Load(), albumSearches.Load(), recordingSearches.Load())
			}
			if len(result.SearchKeys) != 0 || len(result.SearchScores) != 0 {
				t.Fatalf("album-first created search scoring evidence: %+v", result)
			}
			continuation := matchingLocalRecheckRetrievalResult(result)
			continuation.Owner = &MatchingLocalRecheckContinuationOwner{RecheckID: uuid.New(), Due: time.Now()}
			_, err = fetch.ResumeMatchingLocalRecheckMusicBrainz(ctx, persistence.AutomaticFallbackProviderSource{
				ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
			}, captures, continuation)
			if err != nil {
				t.Fatalf("resume direct release retrieval: %v", err)
			}
		})
	}
}

func TestLocalArtistlessCanonicalLookupReusePostgreSQL(t *testing.T) {
	t.Run("direct release fallback", testLocalReleaseIDFallbackUsesDirectLookupPostgreSQL)

	const release = "10000000-0000-4000-8000-000000000001"
	const recording = "10000000-0000-4000-8000-000000000002"
	const track = "10000000-0000-4000-8000-000000000003"
	var lookups atomic.Int32
	var recordingLookups atomic.Int32
	var recordingSearches atomic.Int32
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/release/"+release) {
			lookups.Add(1)
			fmt.Fprintf(w, `{"id":"%s","title":"Album","artist-credit":[],"media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"%s","title":"Song","number":"1","position":1,"recording":{"id":"%s","title":"Song"}}]}]}`, release, track, recording)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/recording/"+recording) {
			recordingLookups.Add(1)
			fmt.Fprintf(w, `{"id":"%s","title":"Direct Song","artist-credit":[],"length":12345,"isrcs":["USABC1234567"],"releases":[]}`, recording)
			return
		}
		if strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/artist") {
			fmt.Fprint(w, `{"created":"2026-01-01T00:00:00Z","count":0,"offset":0,"artists":[]}`)
			return
		}
		if strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/release") {
			fmt.Fprintf(w, `{"created":"2026-01-01T00:00:00Z","count":1,"offset":0,"releases":[{"id":"%s","title":"misleading discovery title","score":99}]}`, release)
			return
		}
		if strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/recording") {
			recordingSearches.Add(1)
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
	scope := &mbcatalog.Scope{Config: config, Source: source}
	for i := range 2 {
		snapshot, err := fetch.musicBrainzCatalog(scope).HydrateShortlist(ctx, scope, []string{release})
		if err != nil {
			t.Fatalf("hydrate shortlist %d: %v", i, err)
		}
		tracks := snapshot.Releases[0].Tracks
		if len(tracks) != 1 || tracks[0].RecordingTitle != "Direct Song" {
			t.Fatalf("hydrate shortlist %d did not project the direct recording: %+v", i, tracks)
		}
		if snapshot.CanonicalDependencies == nil || snapshot.Responses["release-lookup:"+release] == nil {
			t.Fatalf("hydrate shortlist %d lacks canonical continuation evidence", i)
		}
	}
	analysis := uuid.New()
	captures := []persistence.IncomingGroupingCapture{{
		VariantID: &domain.MediaVariantID{1}, WorkID: uuid.New(), RootID: uuid.New(), LocationID: uuid.New(),
		RelativePath: "album/song.flac", CaptureAnalysisID: &analysis, Ready: true, ProbeResult: []byte(matchingAudioProbe), Fingerprint: new("fp"),
		Tags: []byte(`{"ALBUM":["Album"]}`),
	}}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		result, err := fetch.musicBrainzCatalog(scope).Candidates(ctx, members, domain.Default)
		if err != nil {
			t.Fatalf("retrieval %d: %v", i, err)
		}
		if len(result.Evidence) != 1 || result.CanonicalDependencies == nil {
			t.Fatalf("retrieval %d lacks canonical dependency evidence: %+v", i, result)
		}
		if len(result.CanonicalDependencies.Entities) == 0 {
			t.Fatalf("retrieval %d lacks candidate dependency", i)
		}
	}
	captures[0].Tags = []byte(`{"ALBUM":["Album"],"TITLE":["Unrelated"]}`)
	members, err = MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		t.Fatal(err)
	}
	exhausted, err := fetch.musicBrainzCatalog(scope).Candidates(ctx, members, domain.Default)
	if err != nil {
		t.Fatal(err)
	}
	if exhausted.NoResult || len(exhausted.AlbumFirst) != 2 || exhausted.CanonicalDependencies == nil ||
		len(exhausted.CanonicalDependencies.Entities) == 0 {
		t.Fatalf("exhausted stages lost their canonical dependencies: %+v", exhausted)
	}
	continuation := matchingLocalRecheckRetrievalResult(exhausted)
	continuation.Owner = &MatchingLocalRecheckContinuationOwner{RecheckID: uuid.New(), Due: time.Now()}
	requestCount := requests.Load()
	_, err = fetch.ResumeMatchingLocalRecheckMusicBrainz(ctx, persistence.AutomaticFallbackProviderSource{
		ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
	}, captures, continuation)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if requests.Load() != requestCount {
		t.Fatal("resume made a provider request")
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("direct lookups = %d, want one across both retrievals", got)
	}
	if got := recordingLookups.Load(); got != 1 {
		t.Fatalf("direct recording lookups = %d, want one across both hydrations", got)
	}

	captures[0].Tags = []byte(`{"ARTIST":["Unknown Artist"],"TITLE":["Direct Song"],"ISRC":["USABC1234567"]}`)
	recovered, err := fetch.musicBrainzCatalog(scope).Candidates(ctx, persistence.MatchingMembersFromCaptures(captures), domain.Default)
	if err != nil {
		t.Fatalf("recovery after empty artist search: %v", err)
	}
	if recovered.NoResult || recovered.Recovery == nil || len(recovered.Shortlist) != 1 || recovered.Shortlist[0] != release {
		t.Fatalf("unexpected recovery shortlist: %+v", recovered)
	}
	if len(recovered.Layouts) != 1 || len(recovered.Layouts[0].Tracks) != 1 ||
		recovered.Layouts[0].Tracks[0].RecordingTitle != "Direct Song" {
		t.Fatalf("recovery missing direct recording: %+v", recovered.Layouts)
	}
	saved := matchingLocalRecheckRetrievalResult(recovered)
	saved.Owner = &MatchingLocalRecheckContinuationOwner{RecheckID: uuid.New(), Due: time.Now()}
	payload, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var restored MatchingLocalRecheckRetrievalResult
	if err := json.Unmarshal(payload, &restored); err != nil {
		t.Fatal(err)
	}
	providerSource := persistence.AutomaticFallbackProviderSource{
		ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
	}
	requestCount = requests.Load()
	if err := mbcatalog.ValidateRecoveryTarget(persistence.MatchingMembersFromCaptures(captures), restored.Recovery); err != nil {
		t.Fatal(err)
	}
	originalKey := restored.Recovery.Receipts[1].Key
	restored.Recovery.Receipts[1].Key += " changed"
	restored.Evidence[0].QueryKeys[1] = restored.Recovery.Receipts[1].Key
	if !errors.Is(mbcatalog.ValidateRecoveryTarget(persistence.MatchingMembersFromCaptures(captures), restored.Recovery), ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatal("accepted a different ISRC key in both copies of the receipt")
	}
	restored.Recovery.Receipts[1].Key = originalKey
	restored.Evidence[0].QueryKeys[1] = originalKey
	resumed, err := fetch.ResumeMatchingLocalRecheckMusicBrainz(ctx, providerSource, captures, restored)
	if err != nil {
		t.Errorf("resume recovered shortlist: %v (search scores: %+v)", err, restored.SearchScores)
	} else if len(resumed.Shortlist) != 1 || resumed.Shortlist[0] != release ||
		len(resumed.Layouts) != 1 || len(resumed.Layouts[0].Tracks) != 1 ||
		resumed.Layouts[0].Tracks[0].RecordingTitle != "Direct Song" {
		t.Errorf("resume did not restore shortlist: %+v", resumed)
	}
	if requests.Load() != requestCount {
		t.Error("resume made a provider request")
	}
	restored.Recovery.Version++
	requestCount = requests.Load()
	if _, err := fetch.ResumeMatchingLocalRecheckMusicBrainz(ctx, providerSource, captures, restored); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("stale recovery version: got %v, want incomplete", err)
	}
	if requests.Load() != requestCount {
		t.Fatal("stale recovery continuation made a provider request")
	}

	searchCount := recordingSearches.Load()
	repeated, err := fetch.musicBrainzCatalog(scope).Candidates(ctx, persistence.MatchingMembersFromCaptures(captures), domain.Default)
	if err != nil {
		t.Fatalf("recovery with cached recording ISRC: %v", err)
	}
	if repeated.NoResult || len(repeated.Shortlist) != 1 || repeated.Shortlist[0] != release {
		t.Fatalf("unexpected ISRC recovery shortlist: %+v", repeated)
	}
	if recordingSearches.Load() != searchCount {
		t.Fatal("cached recording ISRC triggered recording search")
	}
	if err := mbcatalog.ValidateRecoveryTarget(persistence.MatchingMembersFromCaptures(captures), repeated.Recovery); err != nil {
		t.Fatal(err)
	}
	captures[0].Tags = []byte(`{"ARTIST":["Unknown Artist"],"TITLE":["Direct Song"],"ISRC":["USABC1234567","USABC1234568"]}`)
	mixed, err := fetch.musicBrainzCatalog(scope).Candidates(ctx, persistence.MatchingMembersFromCaptures(captures), domain.Default)
	if err != nil || mixed.Recovery == nil || recordingSearches.Load() != searchCount+1 {
		t.Fatalf("expected one search for the missing code: %v", err)
	}
	if err := mbcatalog.ValidateRecoveryTarget(persistence.MatchingMembersFromCaptures(captures), mixed.Recovery); err != nil {
		t.Fatal(err)
	}
	receipts := mixed.Recovery.Receipts
	mixed.Recovery.Receipts = append(receipts[:2], receipts[3:]...)
	if !errors.Is(mbcatalog.ValidateRecoveryTarget(persistence.MatchingMembersFromCaptures(captures), mixed.Recovery), ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatal("accepted a missing recording search after a partial local ISRC hit")
	}
}
