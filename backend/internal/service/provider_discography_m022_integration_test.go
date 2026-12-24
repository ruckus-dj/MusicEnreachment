//go:build integration

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestM022ConcurrentDiscographyInstancesPostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const other = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var releaseOnce sync.Once
	var mu sync.Mutex
	requests := map[string][]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("artist")
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		mu.Lock()
		requests[id] = append(requests[id], offset)
		mu.Unlock()
		if id == artist && offset == 0 {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		total := 101
		if id == other {
			total = 1
		}
		var items []string
		for i := offset; i < min(offset+100, total); i++ {
			items = append(items, fmt.Sprintf(`{"id":"%08x-0000-4000-8000-000000000000","title":"Release"}`, i+1))
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"release-count":%d,"release-offset":%d,"releases":[%s]}`, total, offset, strings.Join(items, ","))
	}))
	defer server.Close()
	defer releaseOnce.Do(func() { close(release) })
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
	newFetch := func() *ProviderFetchService {
		return NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), persistence.NewProviderCacheRepository(db))
	}
	first, second := newFetch(), newFetch()
	type result struct {
		snapshot *persistence.ArtistDiscographySnapshot
		err      error
	}
	leader := make(chan result, 1)
	go func() {
		snapshot, err := first.ensureArtistDiscographySnapshotForConfig(ctx, config, source, artist, true)
		leader <- result{snapshot, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("leader did not reach provider")
	}
	if _, err := second.ensureArtistDiscographySnapshotForConfig(ctx, config, source, artist, false); !errors.Is(err, persistence.ErrArtistDiscographyBusy) {
		t.Fatalf("concurrent claimant error = %v, want busy", err)
	}
	follower := make(chan result, 1)
	go func() {
		snapshot, err := second.ensureArtistDiscographySnapshotForConfig(ctx, config, source, artist, true)
		follower <- result{snapshot, err}
	}()
	// A different artist must complete while the first artist's request is blocked.
	otherSnapshot, err := second.ensureArtistDiscographySnapshotForConfig(ctx, config, source, other, false)
	if err != nil || otherSnapshot == nil || len(otherSnapshot.ReleaseKeys) != 1 {
		t.Fatalf("independent artist: snapshot=%+v err=%v", otherSnapshot, err)
	}
	releaseOnce.Do(func() { close(release) })
	var results []result
	for _, ch := range []<-chan result{leader, follower} {
		select {
		case got := <-ch:
			results = append(results, got)
		case <-ctx.Done():
			t.Fatal("discography request did not finish")
		}
	}
	want := make([]string, 101)
	for i := range want {
		want[i] = fmt.Sprintf("%08x-0000-4000-8000-000000000000", i+1)
	}
	for _, got := range results {
		if got.err != nil || got.snapshot == nil || !reflect.DeepEqual(got.snapshot.ReleaseKeys, want) {
			t.Fatalf("snapshot=%+v err=%v, want exact membership", got.snapshot, got.err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(requests[artist], []int{0, 100}) || !reflect.DeepEqual(requests[other], []int{0}) {
		t.Fatalf("requests = %v, want one walk per artist", requests)
	}
}

func TestM022ForcedDiscographyVerificationPostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "http://localhost:9000"); err != nil {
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
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artist}
	a := "00000001-0000-4000-8000-000000000000"
	b := "00000002-0000-4000-8000-000000000000"
	c := "00000003-0000-4000-8000-000000000000"
	verify := func(keys []string, fail bool) *persistence.ArtistDiscographySnapshot {
		t.Helper()
		owner := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
		claim, existing, err := cache.ClaimArtistDiscography(ctx, key, owner, time.Now().Add(time.Hour))
		if err != nil || claim == nil || existing != nil {
			t.Fatalf("forced claim=%+v snapshot=%+v err=%v", claim, existing, err)
		}
		defer func() {
			if err := cache.ReleaseArtistDiscographyClaim(ctx, claim); err != nil {
				t.Error(err)
			}
		}()
		items := make([]musicbrainz.Entity, 0, len(keys))
		raw := make([]string, 0, len(keys))
		for _, id := range keys {
			item := fmt.Sprintf(`{"id":"%s","title":"Release"}`, id)
			raw = append(raw, item)
			items = append(items, musicbrainz.Entity{ID: id, Raw: []byte(item)})
		}
		graph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: items})
		if err != nil {
			t.Fatal(err)
		}
		response := persistence.ProviderSuccessfulResponse{
			Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: config.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 0, 100)},
			FetchedAt: time.Now(), Payload: []byte(fmt.Sprintf(`{"release-count":%d,"release-offset":0,"releases":[%s]}`, len(keys), strings.Join(raw, ","))), Graph: graph,
		}
		progress := persistence.ArtistDiscographyProgress{Total: len(keys), ReleaseKeys: keys}
		if fail {
			// A mismatched page must not replace the previously completed snapshot.
			response.Ticket.CacheKey = mbcatalog.ArtistReleaseBrowseKey(artist, 100, 100)
			if err := cache.ApplySuccessfulDiscographyPage(ctx, response, owner, artist, progress, 0, claim); err == nil {
				t.Fatal("invalid page accepted")
			}
		} else {
			if err := cache.ApplySuccessfulDiscographyPage(ctx, response, owner, artist, progress, 0, claim); err != nil {
				t.Fatal(err)
			}
			if err := cache.CompleteArtistDiscography(ctx, persistence.ArtistDiscographyCompletion{
				ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: config.Identity,
				ArtistMBID: artist, ReleaseCount: len(keys), ReleaseKeys: keys, Owner: &owner, Claim: claim,
			}); err != nil {
				t.Fatal(err)
			}
		}
		snapshot, err := cache.ReadArtistDiscography(ctx, key)
		if err != nil || snapshot == nil {
			t.Fatalf("snapshot=%+v err=%v", snapshot, err)
		}
		return snapshot
	}
	first := verify([]string{a, b}, false)
	reordered := verify([]string{b, a}, false)
	if reordered.ContentRevision != first.ContentRevision || !reflect.DeepEqual(reordered.ReleaseKeys, first.ReleaseKeys) {
		t.Fatalf("reorder changed snapshot: before=%+v after=%+v", first, reordered)
	}
	changed := verify([]string{a, c}, false)
	if changed.ContentRevision != first.ContentRevision+1 || !reflect.DeepEqual(changed.ReleaseKeys, []string{a, c}) {
		t.Fatalf("substitution snapshot=%+v, first=%+v", changed, first)
	}
	afterFailure := verify([]string{a, b}, true)
	if !reflect.DeepEqual(afterFailure, changed) {
		t.Fatalf("failed verification changed snapshot: before=%+v after=%+v", changed, afterFailure)
	}
	owner := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
	claim, _, err := cache.ClaimArtistDiscography(ctx, key, owner, time.Now().Add(time.Hour))
	if err != nil || claim == nil {
		t.Fatalf("partial verification claim=%+v err=%v", claim, err)
	}
	defer func() {
		if err := cache.ReleaseArtistDiscographyClaim(ctx, claim); err != nil {
			t.Error(err)
		}
	}()
	keys := make([]string, 100)
	items := make([]musicbrainz.Entity, 100)
	raw := make([]string, 100)
	for i := range keys {
		keys[i] = fmt.Sprintf("%08x-0000-4000-8000-000000000000", i+1)
		raw[i] = fmt.Sprintf(`{"id":"%s","title":"Release"}`, keys[i])
		items[i] = musicbrainz.Entity{ID: keys[i], Raw: []byte(raw[i])}
	}
	graph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: items})
	if err != nil {
		t.Fatal(err)
	}
	firstPage := persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: config.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 0, 100)},
		FetchedAt: time.Now(), Payload: []byte(fmt.Sprintf(`{"release-count":101,"release-offset":0,"releases":[%s]}`, strings.Join(raw, ","))), Graph: graph,
	}
	if err := cache.ApplySuccessfulDiscographyPage(ctx, firstPage, owner, artist, persistence.ArtistDiscographyProgress{Total: 101, ReleaseKeys: keys}, 0, claim); err != nil {
		t.Fatalf("accept partial first page: %v", err)
	}
	// The attempted next page repeats an already accepted release.
	duplicateRaw := fmt.Sprintf(`{"id":"%s","title":"Release"}`, keys[0])
	duplicateGraph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{ID: keys[0], Raw: []byte(duplicateRaw)}}})
	if err != nil {
		t.Fatal(err)
	}
	nextPage := persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: config.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 100, 100)},
		FetchedAt: time.Now(), Payload: []byte(`{"release-count":101,"release-offset":100,"releases":[` + duplicateRaw + `]}`), Graph: duplicateGraph,
	}
	if err := cache.ApplySuccessfulDiscographyPage(ctx, nextPage, owner, artist, persistence.ArtistDiscographyProgress{Total: 101, ReleaseKeys: append(keys, keys[0])}, 100, claim); err == nil {
		t.Fatal("duplicate second page accepted")
	}
	afterPartial, err := cache.ReadArtistDiscography(ctx, key)
	if err != nil || !reflect.DeepEqual(afterPartial, changed) {
		t.Fatalf("partial verification changed completed snapshot: before=%+v after=%+v err=%v", changed, afterPartial, err)
	}
	reuseOwner := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
	reuseClaim, reuse, err := cache.ClaimArtistDiscography(ctx, key, reuseOwner, time.Time{})
	if err != nil || reuseClaim != nil || !reflect.DeepEqual(reuse, changed) {
		t.Fatalf("completed snapshot not reusable after partial failure: claim=%+v snapshot=%+v err=%v", reuseClaim, reuse, err)
	}
}

func TestM022ConfigurationRotationFencesBlockedWalkPostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const releaseID = "00000001-0000-4000-8000-000000000000"
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	entered, unblock := make(chan struct{}, 1), make(chan struct{})
	var unblockOnce sync.Once
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-unblock:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"release-count":0,"release-offset":0,"releases":[]}`)
	}))
	defer oldServer.Close()
	defer unblockOnce.Do(func() { close(unblock) })
	newServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"release-count":1,"release-offset":0,"releases":[{"id":"%s","title":"New source"}]}`, releaseID)
	}))
	defer newServer.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", oldServer.URL); err != nil {
		t.Fatal(err)
	}
	oldConfig, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	oldSource, err := cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(oldConfig), oldConfig.Identity)
	if err != nil {
		t.Fatal(err)
	}
	fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, oldServer.Client(), nil), cache)
	finished := make(chan error, 1)
	go func() { finished <- fetch.ensureArtistDiscographyForConfig(ctx, oldConfig, oldSource, artist, nil) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("old walk did not reach provider")
	}
	oldKey := persistence.ArtistDiscographyKey{ProviderSourceID: oldSource.ID, ConfigurationIdentity: oldConfig.Identity, ArtistMBID: artist}
	var token, ownerID uuid.UUID
	if err := db.NewRaw(`SELECT token, owner_id FROM provider_artist_discography_lease WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?`, oldSource.ID, oldConfig.Identity, artist).Scan(ctx, &token, &ownerID); err != nil {
		t.Fatal(err)
	}
	oldClaim := &persistence.ArtistDiscographyClaim{Key: oldKey, Token: token}
	oldOwner := persistence.ArtistDiscographyOwner{Inline: ownerID}
	keys := make([]string, 100)
	raw := make([]string, 100)
	items := make([]musicbrainz.Entity, 100)
	for i := range keys {
		keys[i] = fmt.Sprintf("%08x-0000-4000-8000-000000000000", i+1)
		raw[i] = fmt.Sprintf(`{"id":"%s","title":"Old source"}`, keys[i])
		items[i] = musicbrainz.Entity{ID: keys[i], Raw: []byte(raw[i])}
	}
	graph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: items})
	if err != nil {
		t.Fatal(err)
	}
	firstPage := persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: oldSource.ID, ProviderID: oldSource.ProviderID, ConfigurationIdentity: oldConfig.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 0, 100)},
		FetchedAt: time.Now(), Payload: []byte(fmt.Sprintf(`{"release-count":101,"release-offset":0,"releases":[%s]}`, strings.Join(raw, ","))), Graph: graph,
	}
	if err := cache.ApplySuccessfulDiscographyPage(ctx, firstPage, oldOwner, artist, persistence.ArtistDiscographyProgress{Total: 101, ReleaseKeys: keys}, 0, oldClaim); err != nil {
		t.Fatalf("seed accepted page under held claim: %v", err)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", newServer.URL); err != nil {
		t.Fatal(err)
	}
	newConfig, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newSource, err := cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(newConfig), newConfig.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if oldSource.ID == newSource.ID || oldConfig.Identity == newConfig.Identity {
		t.Fatalf("rotation did not change source and identity: old=%+v new=%+v", oldSource, newSource)
	}
	lastID := "00000065-0000-4000-8000-000000000000"
	lastRaw := fmt.Sprintf(`{"id":"%s","title":"Old source"}`, lastID)
	lastGraph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: []musicbrainz.Entity{{ID: lastID, Raw: []byte(lastRaw)}}})
	if err != nil {
		t.Fatal(err)
	}
	response := persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: oldSource.ID, ProviderID: oldSource.ProviderID, ConfigurationIdentity: oldConfig.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 100, 100)},
		FetchedAt: time.Now(), Payload: []byte(`{"release-count":101,"release-offset":100,"releases":[` + lastRaw + `]}`), Graph: lastGraph,
	}
	allKeys := append(keys, lastID)
	progress := persistence.ArtistDiscographyProgress{Total: 101, ReleaseKeys: allKeys}
	if err := cache.ApplySuccessfulDiscographyPage(ctx, response, oldOwner, artist, progress, 100, oldClaim); err == nil || !strings.Contains(err.Error(), "configuration changed") {
		t.Fatalf("old page error=%v, want configuration changed", err)
	}
	if err := cache.CompleteArtistDiscography(ctx, persistence.ArtistDiscographyCompletion{
		ProviderSourceID: oldSource.ID, ProviderID: oldSource.ProviderID, ConfigurationIdentity: oldConfig.Identity,
		ArtistMBID: artist, ReleaseCount: 101, ReleaseKeys: allKeys, Owner: &oldOwner, Claim: oldClaim,
	}); err == nil || !strings.Contains(err.Error(), "configuration changed") {
		t.Fatalf("old completion error=%v, want configuration changed", err)
	}
	newFetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, newServer.Client(), nil), cache)
	snapshot, err := newFetch.ensureArtistDiscographySnapshotForConfig(ctx, newConfig, newSource, artist, false)
	if err != nil || snapshot == nil || !reflect.DeepEqual(snapshot.ReleaseKeys, []string{releaseID}) || snapshot.Key.ProviderSourceID != newSource.ID {
		t.Fatalf("new source snapshot=%+v err=%v", snapshot, err)
	}
	unblockOnce.Do(func() { close(unblock) })
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("blocked old walk succeeded after rotation")
		}
	case <-ctx.Done():
		t.Fatal("old walk did not finish")
	}
	after, err := cache.ReadArtistDiscography(ctx, snapshot.Key)
	if err != nil || !reflect.DeepEqual(after, snapshot) {
		t.Fatalf("old walk changed new snapshot: before=%+v after=%+v err=%v", snapshot, after, err)
	}
	var oldRows int
	if err := db.NewRaw(`SELECT count(*) FROM provider_artist_discography WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?`, oldSource.ID, oldConfig.Identity, artist).Scan(ctx, &oldRows); err != nil || oldRows != 0 {
		t.Fatalf("old source completion rows=%d err=%v", oldRows, err)
	}
}

func TestM022ExpiredDiscographyLeaseFencesOldOwnerPostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "http://localhost:9000"); err != nil {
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
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: artist}
	oldOwner := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
	newOwner := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
	old, _, err := cache.ClaimArtistDiscography(ctx, key, oldOwner, time.Time{})
	if err != nil || old == nil {
		t.Fatalf("old claim=%+v err=%v", old, err)
	}
	response := persistence.ProviderSuccessfulResponse{
		Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: config.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(artist, 0, 100)},
		FetchedAt: time.Now(), Payload: []byte(`{"release-count":0,"release-offset":0,"releases":[]}`),
	}
	progress := persistence.ArtistDiscographyProgress{Total: 0, ReleaseKeys: []string{}}
	if err := cache.ApplySuccessfulDiscographyPage(ctx, response, oldOwner, artist, progress, 0, old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography_lease SET expires_at=clock_timestamp()-interval '1 second' WHERE token=?`, old.Token); err != nil {
		t.Fatal(err)
	}
	next, snapshot, err := cache.ClaimArtistDiscography(ctx, key, newOwner, time.Time{})
	if err != nil || next == nil || snapshot != nil || next.Token == old.Token {
		t.Fatalf("takeover claim=%+v snapshot=%+v err=%v", next, snapshot, err)
	}
	checkpoint, err := cache.LoadArtistDiscographyProgress(ctx, newOwner, source.ID, config.Identity, artist)
	if err != nil || checkpoint != nil {
		t.Fatalf("new owner inherited checkpoint=%+v err=%v", checkpoint, err)
	}
	if err := cache.ApplySuccessfulDiscographyPage(ctx, response, oldOwner, artist, progress, 0, old); !errors.Is(err, persistence.ErrArtistDiscographyClaimStale) {
		t.Fatalf("old page error=%v", err)
	}
	if err := cache.ResetArtistDiscographyProgress(ctx, old, oldOwner); !errors.Is(err, persistence.ErrArtistDiscographyClaimStale) {
		t.Fatalf("old reset error=%v", err)
	}
	completion := persistence.ArtistDiscographyCompletion{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: config.Identity, ArtistMBID: artist, ReleaseCount: 0, ReleaseKeys: []string{}, Owner: &oldOwner, Claim: old}
	if err := cache.CompleteArtistDiscography(ctx, completion); !errors.Is(err, persistence.ErrArtistDiscographyClaimStale) {
		t.Fatalf("old completion error=%v", err)
	}
	if err := cache.ApplySuccessfulDiscographyPage(ctx, response, newOwner, artist, progress, 0, next); err != nil {
		t.Fatal(err)
	}
	completion.Owner, completion.Claim = &newOwner, next
	if _, err := db.ExecContext(ctx, `ALTER TABLE provider_artist_discography ADD CONSTRAINT reject_completion CHECK (false)`); err != nil {
		t.Fatal(err)
	}
	if err := cache.CompleteArtistDiscography(ctx, completion); err == nil {
		t.Fatal("completion succeeded despite rejected snapshot")
	}
	var retained bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM provider_artist_discography_lease l JOIN artist_discography_checkpoint c
		USING (provider_source_id,configuration_identity,artist_mbid,owner_kind,owner_id)
		WHERE l.token=? AND l.owner_id=? AND c.release_total=0 AND c.next_offset=0
	) AND NOT EXISTS (SELECT 1 FROM provider_artist_discography WHERE provider_source_id=?)`,
		next.Token, newOwner.Inline, source.ID).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("rejected snapshot did not restore lease and checkpoint: retained=%t err=%v", retained, err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE provider_artist_discography DROP CONSTRAINT reject_completion`); err != nil {
		t.Fatal(err)
	}
	if err := cache.CompleteArtistDiscography(ctx, completion); err != nil {
		t.Fatal(err)
	}
	snapshot, err = cache.ReadArtistDiscography(ctx, key)
	if err != nil || snapshot == nil || len(snapshot.ReleaseKeys) != 0 {
		t.Fatalf("verified empty snapshot=%+v err=%v", snapshot, err)
	}
}
