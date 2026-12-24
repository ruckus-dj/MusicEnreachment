//go:build integration

package service

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestArtistDiscographyTraversalPostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	for _, tc := range []struct {
		name       string
		total      int
		failSecond bool
		short      bool
		wantError  bool
	}{
		{name: "empty", total: 0},
		{name: "multiple pages", total: 101},
		{name: "failed page", total: 101, failSecond: true, wantError: true},
		{name: "short page", total: 101, short: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testpostgres.OpenMigrated(t)
			ctx := t.Context()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
				if tc.failSecond && offset > 0 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				count := min(100, tc.total-offset)
				if tc.short && count > 0 {
					count--
				}
				items := make([]string, 0, count)
				for i := 0; i < count; i++ {
					items = append(items, fmt.Sprintf(`{"id":"%08x-0000-4000-8000-000000000000","title":"Release"}`, offset+i+1))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"release-count":%d,"release-offset":%d,"releases":[%s]}`, tc.total, offset, strings.Join(items, ","))
			}))
			defer server.Close()
			registry := settings.New(persistence.NewSettingsRepository(db), nil)
			if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
				t.Fatal(err)
			}
			cache := persistence.NewProviderCacheRepository(db)
			fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
			source, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
			if err != nil {
				t.Fatal(err)
			}
			key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, ArtistMBID: artist}
			_, err = fetch.ensureCatalogDiscography(ctx, key, false)
			if (err != nil) != tc.wantError {
				t.Fatalf("ensureCatalogDiscography error = %v, want error %v", err, tc.wantError)
			}
			var count int
			if err := db.NewRaw(`SELECT count(*) FROM provider_artist_discography`).Scan(ctx, &count); err != nil {
				t.Fatal(err)
			}
			if (count == 0) != tc.wantError {
				t.Fatalf("completion markers = %d, want error %v", count, tc.wantError)
			}
			if err := db.NewRaw(`SELECT count(*) FROM provider_response_cache WHERE cache_key LIKE 'artist-release-browse:%'`).Scan(ctx, &count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatalf("shared browse pages = %d, want none", count)
			}
		})
	}
}

func TestArtistDiscographyOperationResumeAndFencePostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	var firstPage, secondPage atomic.Int32
	var fail atomic.Bool
	var replaceEpoch atomic.Bool
	id := uuid.New()
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if offset == 0 {
			firstPage.Add(1)
		} else {
			secondPage.Add(1)
			if fail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if replaceEpoch.Swap(false) {
				if _, err := db.ExecContext(ctx, `UPDATE operation SET provider_execution_epoch=3 WHERE id=?`, id); err != nil {
					t.Errorf("replace epoch: %v", err)
				}
			}
		}
		items := make([]string, 0)
		for i := offset; i < min(offset+100, 101); i++ {
			items = append(items, fmt.Sprintf(`{"id":"%08x-0000-4000-8000-000000000000","title":"Release"}`, i+1))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"release-count":101,"release-offset":%d,"releases":[%s]}`, offset, strings.Join(items, ","))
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
	if _, err := db.ExecContext(ctx, `INSERT INTO operation
		(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,provider_source_id,provider_configuration_identity,provider_cache_key)
		VALUES (?,'provider_artist_release_browse','running','fetching_provider','{}',1,12,1,?,?,?)`,
		id, source.ID, config.Identity, mbcatalog.ArtistDiscographyKey(artist)); err != nil {
		t.Fatal(err)
	}
	fence := persistence.ProviderDeliveryFence{OperationID: id, Attempt: 1, RiverJobID: 12, ExecutionEpoch: 1}
	owner := &persistence.ArtistDiscographyOwner{Operation: &fence}
	fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	if err := fetch.ensureArtistDiscographyForConfig(ctx, config, source, artist, owner); err == nil {
		t.Fatal("expected second page failure")
	}
	var checkpoints, releases int
	if err := db.NewRaw(`SELECT count(*),coalesce(max(next_offset),0) FROM artist_discography_checkpoint`).Scan(ctx, &checkpoints, &releases); err != nil {
		t.Fatal(err)
	}
	if checkpoints != 1 || releases != 100 {
		t.Fatalf("checkpoint count=%d offset=%d", checkpoints, releases)
	}
	otherID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO operation
		(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,provider_source_id,provider_configuration_identity,provider_cache_key)
		VALUES (?,'provider_artist_release_browse','running','fetching_provider','{}',1,13,1,?,?,?)`,
		otherID, source.ID, config.Identity, mbcatalog.ArtistDiscographyKey(artist)); err != nil {
		t.Fatal(err)
	}
	other := persistence.ArtistDiscographyOwner{Operation: &persistence.ProviderDeliveryFence{
		OperationID: otherID, Attempt: 1, RiverJobID: 13, ExecutionEpoch: 1,
	}}
	progress, err := cache.LoadArtistDiscographyProgress(ctx, other, source.ID, config.Identity, artist)
	if err != nil || progress != nil {
		t.Fatalf("another owner's progress = %+v, %v", progress, err)
	}
	// A release projected by an unrelated request is not evidence that it
	// appeared on this owner's next page.
	foreignID := "ffffffff-ffff-4fff-8fff-ffffffffffff"
	foreignRaw := []byte(`{"id":"` + foreignID + `","title":"Foreign"}`)
	foreignGraph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{
		Items: []musicbrainz.Entity{{ID: foreignID, Raw: foreignRaw}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ticket := persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID,
		ConfigurationIdentity: config.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 100, 100)}
	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now(), Payload: []byte(`{"release-count":1,"release-offset":0,"releases":[` + string(foreignRaw) + `]}`),
		Graph: foreignGraph,
	}); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := cache.LoadArtistDiscographyProgress(ctx, *owner, source.ID, config.Identity, artist)
	if err != nil || checkpoint == nil {
		t.Fatalf("load checkpoint = %+v, %v", checkpoint, err)
	}
	actualID := "00000065-0000-4000-8000-000000000000"
	actualRaw := []byte(`{"id":"` + actualID + `","title":"Release"}`)
	actualGraph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{
		Items: []musicbrainz.Entity{{ID: actualID, Raw: actualRaw}},
	})
	if err != nil {
		t.Fatal(err)
	}
	response := persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(),
		Payload: []byte(`{"release-count":101,"release-offset":100,"releases":[` + string(actualRaw) + `]}`), Graph: actualGraph}
	claim, _, err := cache.ClaimArtistDiscography(ctx, persistence.ArtistDiscographyKey{
		ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artist,
	}, *owner, time.Time{})
	if err != nil || claim == nil {
		t.Fatalf("claim discography = %+v, %v", claim, err)
	}
	forged := persistence.ArtistDiscographyProgress{Total: 101, ReleaseKeys: append(append([]string(nil), checkpoint.ReleaseKeys...), foreignID)}
	if err := cache.ApplySuccessfulDiscographyPage(ctx, response, *owner, artist, forged, 100, claim); err == nil {
		t.Fatal("foreign projected release accepted as checkpoint suffix")
	}
	valid := persistence.ArtistDiscographyProgress{Total: 101, ReleaseKeys: append(append([]string(nil), checkpoint.ReleaseKeys...), actualID)}
	wrongPage := response
	wrongPage.Ticket.CacheKey = mbcatalog.ArtistReleaseBrowseKey(artist, 0, 100)
	if err := cache.ApplySuccessfulDiscographyPage(ctx, wrongPage, *owner, artist, valid, 100, claim); err == nil {
		t.Fatal("wrong page key accepted")
	}
	wrongGraph := response
	wrongGraph.Graph = foreignGraph
	if err := cache.ApplySuccessfulDiscographyPage(ctx, wrongGraph, *owner, artist, valid, 100, claim); err == nil {
		t.Fatal("foreign graph accepted for browse page")
	}
	for _, tc := range []struct {
		name     string
		response persistence.ProviderSuccessfulResponse
	}{
		{name: "changed total", response: persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(),
			Payload: []byte(`{"release-count":102,"release-offset":100,"releases":[` + string(actualRaw) + `]}`), Graph: actualGraph}},
		{name: "wrong limit", response: persistence.ProviderSuccessfulResponse{
			Ticket: persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID,
				ConfigurationIdentity: config.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 100, 50)},
			FetchedAt: time.Now(), Payload: response.Payload, Graph: actualGraph}},
		{name: "duplicate prior release", response: persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(),
			Payload: []byte(`{"release-count":101,"release-offset":100,"releases":[{"id":"00000001-0000-4000-8000-000000000000","title":"Release"}]}`), Graph: actualGraph}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := cache.ApplySuccessfulDiscographyPage(ctx, tc.response, *owner, artist, valid, 100, claim); err == nil {
				t.Fatal("invalid browse page accepted")
			}
		})
	}
	checkpointAfter, err := cache.LoadArtistDiscographyProgress(ctx, *owner, source.ID, config.Identity, artist)
	if err != nil || checkpointAfter == nil || len(checkpointAfter.ReleaseKeys) != 100 {
		t.Fatalf("forged page changed checkpoint: %+v, %v", checkpointAfter, err)
	}
	if err := cache.ReleaseArtistDiscographyClaim(ctx, claim); err != nil {
		t.Fatal(err)
	}
	firstBefore, secondBefore := firstPage.Load(), secondPage.Load()
	if _, err := db.ExecContext(ctx, `UPDATE operation SET provider_execution_epoch=2 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	fail.Store(false)
	if err := fetch.ensureArtistDiscographyForConfig(ctx, config, source, artist, owner); err == nil {
		t.Fatal("stale epoch accepted")
	}
	if firstPage.Load() != firstBefore || secondPage.Load() != secondBefore {
		t.Fatal("stale delivery performed a request")
	}
	fence.ExecutionEpoch = 2
	replaceEpoch.Store(true)
	if err := fetch.ensureArtistDiscographyForConfig(ctx, config, source, artist, owner); err == nil {
		t.Fatal("delivery replaced during browse was accepted")
	}
	var projected, markers int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM provider_source_entity WHERE entity_kind='release'),
		(SELECT count(*) FROM provider_artist_discography)`).Scan(ctx, &projected, &markers); err != nil {
		t.Fatal(err)
	}
	if projected != 101 || markers != 0 {
		t.Fatalf("stale delivery wrote projection or completion: releases=%d markers=%d", projected, markers)
	}
	fence.ExecutionEpoch = 3
	if err := fetch.ensureArtistDiscographyForConfig(ctx, config, source, artist, owner); err != nil {
		t.Fatal(err)
	}
	if firstPage.Load() != firstBefore || secondPage.Load() != secondBefore+2 {
		t.Fatalf("requests first=%d second=%d", firstPage.Load(), secondPage.Load())
	}
	if err := db.NewRaw(`SELECT count(*) FROM artist_discography_checkpoint`).Scan(ctx, &checkpoints); err != nil || checkpoints != 0 {
		t.Fatalf("checkpoints after success=%d err=%v", checkpoints, err)
	}
}

func TestArtistDiscographyResumedCursorDriftRestartsPostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	for _, drift := range []string{"changed total", "duplicate", "repeated invalid"} {
		t.Run(drift, func(t *testing.T) {
			ctx := t.Context()
			db := testpostgres.OpenMigrated(t)
			var phase atomic.Int32
			var offsets []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
				offsets = append(offsets, offset)
				w.Header().Set("Content-Type", "application/json")
				if phase.Load() == 0 && offset == 100 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if phase.Load() == 1 {
					if offset == 100 {
						total := 101
						if drift != "duplicate" {
							total = 102
						}
						_, _ = fmt.Fprintf(w, `{"release-count":%d,"release-offset":100,"releases":[{"id":"00000001-0000-4000-8000-000000000000","title":"Release"}]}`, total)
						return
					}
					if drift != "repeated invalid" {
						_, _ = fmt.Fprint(w, `{"release-count":1,"release-offset":0,"releases":[{"id":"ffffffff-ffff-4fff-8fff-ffffffffffff","title":"New"}]}`)
						return
					}
				}
				items := make([]string, 0, 100)
				for i := 1; i <= 100; i++ {
					items = append(items, fmt.Sprintf(`{"id":"%08x-0000-4000-8000-000000000000","title":"Release"}`, i))
				}
				_, _ = fmt.Fprintf(w, `{"release-count":101,"release-offset":0,"releases":[%s]}`, strings.Join(items, ","))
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
			id := uuid.New()
			if _, err := db.ExecContext(ctx, `INSERT INTO operation
				(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,provider_source_id,provider_configuration_identity,provider_cache_key)
				VALUES (?,'provider_artist_release_browse','running','fetching_provider','{}',1,12,1,?,?,?)`,
				id, source.ID, config.Identity, mbcatalog.ArtistDiscographyKey(artist)); err != nil {
				t.Fatal(err)
			}
			owner := &persistence.ArtistDiscographyOwner{Operation: &persistence.ProviderDeliveryFence{OperationID: id, Attempt: 1, RiverJobID: 12, ExecutionEpoch: 1}}
			fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
			if err := fetch.ensureArtistDiscographyForConfig(ctx, config, source, artist, owner); err == nil || errors.Is(err, ErrInvalidArtistDiscographyEvidence) {
				t.Fatal("expected transient page failure")
			}
			progress, err := cache.LoadArtistDiscographyProgress(ctx, *owner, source.ID, config.Identity, artist)
			if err != nil || progress == nil || len(progress.ReleaseKeys) != 100 {
				t.Fatalf("transient failure lost checkpoint: %+v, %v", progress, err)
			}
			offsets = nil
			phase.Store(1)
			err = fetch.ensureArtistDiscographyForConfig(ctx, config, source, artist, owner)
			if drift == "repeated invalid" {
				if !errors.Is(err, ErrInvalidArtistDiscographyEvidence) || fmt.Sprint(offsets) != "[100 0 100]" {
					t.Fatalf("repeated drift: offsets=%v error=%v", offsets, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(offsets) != "[100 0]" {
				t.Fatalf("offsets = %v", offsets)
			}
			snapshot, err := cache.ReadArtistDiscography(ctx, persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artist})
			if err != nil || snapshot == nil || len(snapshot.ReleaseKeys) != 1 || snapshot.ReleaseKeys[0] != "ffffffff-ffff-4fff-8fff-ffffffffffff" {
				t.Fatalf("snapshot = %+v, %v", snapshot, err)
			}
		})
	}
}
