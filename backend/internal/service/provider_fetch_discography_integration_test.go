//go:build integration

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
	"github.com/uptrace/bun"
)

const discographyArtist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

func writeDiscographyPage(w http.ResponseWriter, offset, total int) {
	var items []string
	for i := offset; i < min(offset+100, total); i++ {
		items = append(items, fmt.Sprintf(`{"id":"%08x-0000-4000-8000-000000000000","title":"Release"}`, i+1))
	}
	_, _ = fmt.Fprintf(w, `{"release-count":%d,"release-offset":%d,"releases":[%s]}`, total, offset, strings.Join(items, ","))
}

func discographyOperation(t *testing.T, db *bun.DB, source persistence.ProviderSource, config settings.MusicBrainzConfig, id uuid.UUID, jobID int64) *persistence.ArtistDiscographyOwner {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO operation
		(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,provider_source_id,provider_configuration_identity,provider_cache_key)
		VALUES (?,'provider_artist_release_browse','running','fetching_provider','{}',1,?,1,?,?,?)`,
		id, jobID, source.ID, config.Identity, mbcatalog.ArtistDiscographyKey(discographyArtist)); err != nil {
		t.Fatal(err)
	}

	return &persistence.ArtistDiscographyOwner{Operation: &persistence.ProviderDeliveryFence{OperationID: id, Attempt: 1, RiverJobID: jobID, ExecutionEpoch: 1}}
}

func TestArtistDiscographyTraversalPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	type scenario struct {
		name              string
		total             int
		failSecond, short bool
	}
	var current atomic.Pointer[scenario]
	fetch, config, source := newMusicBrainzFetch(t, db, discographyTransport(func(w http.ResponseWriter, offset int) error {
		tc := current.Load()
		switch {
		case tc.short:
			_, _ = fmt.Fprint(w, `{"release-count":2,"release-offset":0,"releases":[{"id":"00000001-0000-4000-8000-000000000000","title":"Release"}]}`)
		case tc.failSecond && offset > 0:
			return context.DeadlineExceeded
		default:
			writeDiscographyPage(w, offset, tc.total)
		}
		return nil
	}))
	for _, tc := range []scenario{
		{name: "empty"},
		{name: "multiple pages", total: 101},
		{name: "failed page", total: 101, failSecond: true},
		{name: "short page", short: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current.Store(&tc)
			key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: uuid.NewString()}
			snapshot, err := fetch.ensureCatalogDiscography(ctx, key, false)
			if tc.failSecond || tc.short {
				want := musicbrainz.ErrTemporarilyUnavailable
				if tc.short {
					want = ErrInvalidArtistDiscographyEvidence
				}
				if !errors.Is(err, want) {
					t.Fatalf("traversal error = %v, want %v", err, want)
				}
				if saved, err := fetch.cache.ReadArtistDiscography(ctx, key); err != nil || saved != nil {
					t.Fatalf("failed traversal snapshot=%v err=%v", saved, err)
				}
			} else if err != nil || snapshot == nil || len(snapshot.ReleaseKeys) != tc.total {
				t.Fatalf("snapshot=%v err=%v", snapshot, err)
			}
		})
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM provider_response_cache WHERE cache_key LIKE 'artist-release-browse:%'`).Scan(ctx, &count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("shared browse pages = %d, want none", count)
	}
}

func TestArtistDiscographyOperationResumeAndFencePostgreSQL(t *testing.T) {
	t.Parallel()
	const artist = discographyArtist
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	var firstPage, secondPage atomic.Int32
	var fail atomic.Bool
	var replaceEpoch atomic.Bool
	id := uuid.New()
	fail.Store(true)
	fetch, config, source := newMusicBrainzFetch(t, db, discographyTransport(func(w http.ResponseWriter, offset int) error {
		if offset == 0 {
			firstPage.Add(1)
		} else {
			secondPage.Add(1)
			if fail.Load() {
				return context.DeadlineExceeded
			}
			if replaceEpoch.Swap(false) {
				if _, err := db.ExecContext(ctx, `UPDATE operation SET provider_execution_epoch=3 WHERE id=?`, id); err != nil {
					t.Errorf("replace epoch: %v", err)
				}
			}
		}
		writeDiscographyPage(w, offset, 101)
		return nil
	}))
	cache := fetch.cache
	owner := discographyOperation(t, db, source, config, id, 12)
	if err := fetch.ensureArtistDiscographyForConfig(ctx, config, source, artist, owner); !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		t.Fatalf("expected temporary second page failure, got %v", err)
	}
	var checkpoints, releases int
	if err := db.NewRaw(`SELECT count(*),coalesce(max(next_offset),0) FROM artist_discography_checkpoint`).Scan(ctx, &checkpoints, &releases); err != nil {
		t.Fatal(err)
	}
	if checkpoints != 1 || releases != 100 {
		t.Fatalf("checkpoint count=%d offset=%d", checkpoints, releases)
	}
	other := discographyOperation(t, db, source, config, uuid.New(), 13)
	progress, err := cache.LoadArtistDiscographyProgress(ctx, *other, source.ID, config.Identity, artist)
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
	owner.Operation.ExecutionEpoch = 2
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
	owner.Operation.ExecutionEpoch = 3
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
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	var resumed atomic.Bool
	var requests atomic.Int32
	fetch, config, source := newMusicBrainzFetch(t, db, discographyTransport(func(w http.ResponseWriter, offset int) error {
		if !resumed.Load() {
			if offset == 0 {
				writeDiscographyPage(w, offset, 101)
				return nil
			}
			return context.DeadlineExceeded
		}
		// Each resume must start at 100 and restart at zero.
		i := requests.Add(1)
		expected := [...]int{100, 0, 100, 100, 0}
		if i > 5 || offset != expected[i-1] {
			t.Errorf("unexpected request %d at offset %d", i, offset)
			return errors.New("unexpected browse offset")
		}
		switch i {
		case 1, 3:
			writeDiscographyPage(w, offset, 102)
		case 2:
			writeDiscographyPage(w, offset, 101)
		case 4:
			_, _ = fmt.Fprint(w, `{"release-count":101,"release-offset":100,"releases":[{"id":"00000001-0000-4000-8000-000000000000","title":"Release"}]}`)
		case 5:
			_, _ = fmt.Fprint(w, `{"release-count":1,"release-offset":0,"releases":[{"id":"ffffffff-ffff-4fff-8fff-ffffffffffff","title":"New"}]}`)
		}
		return nil
	}))
	owner := discographyOperation(t, db, source, config, uuid.New(), 12)
	run := func() error {
		return fetch.ensureArtistDiscographyForConfig(ctx, config, source, discographyArtist, owner)
	}
	if err := run(); !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		t.Fatalf("expected page failure, got %v", err)
	}
	resumed.Store(true)
	if err := run(); !errors.Is(err, ErrInvalidArtistDiscographyEvidence) || requests.Load() != 3 {
		t.Fatalf("repeated drift: requests=%d error=%v", requests.Load(), err)
	}
	if err := run(); err != nil || requests.Load() != 5 {
		t.Fatalf("overlap: requests=%d error=%v", requests.Load(), err)
	}
	snapshot, err := fetch.cache.ReadArtistDiscography(ctx, persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: discographyArtist})
	if err != nil || snapshot == nil || len(snapshot.ReleaseKeys) != 1 || snapshot.ReleaseKeys[0] != "ffffffff-ffff-4fff-8fff-ffffffffffff" {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
}
