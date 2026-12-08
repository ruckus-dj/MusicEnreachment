//go:build integration

package jobs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzTTLSweepRunOnStartPostgreSQL(t *testing.T) {
	const dueID = "11111111-1111-4111-8111-111111111111"
	const freshID = "22222222-2222-4222-8222-222222222222"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/ws/2/artist/"+dueID || r.URL.Query().Has("query") {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"name":"Fixture","sort-name":"Fixture","genres":[]}`, dueID)
	}))
	defer server.Close()

	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	source, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	due := now.Add(-time.Duration(settings.DefaultMusicBrainzMetadataTTLHours)*time.Hour - time.Hour)
	for id, checked := range map[string]time.Time{dueID: due, freshID: now} {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,'artist',?,0,0,1,?)`, source.ID, source.ProviderID, id, checked); err != nil {
			t.Fatal(err)
		}
	}

	sweepWorker := NewMusicBrainzTTLSweepWorker(nil)
	fetchWorker := NewProviderFetchWorker(fetch, nil)
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, sweepWorker)
		river.AddWorker(workers, fetchWorker)
	}, NewMusicBrainzTTLSweepPeriodicJob())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fetch.WithDurableOperations(repo, client)
	sweepWorker.sweeper = service.NewMusicBrainzTTLSweep(fetch, repo, client)
	fetchWorker.operations = service.NewOperationsWithRiver(repo, client)
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		if err := client.Stop(stopCtx); err != nil {
			t.Errorf("stop River: %v", err)
		}
	}()

	// Both jobs must finish before the deadline, well before the next minute tick.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind IN (?,?) AND state='completed'`,
			(MusicBrainzTTLSweepArgs{}).Kind(), (service.MusicBrainzTTLBackgroundArgs{}).Kind()).Scan(ctx, &count); err != nil {
			t.Fatal(err)
		}
		if count == 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for sweep and delivery: %v (completed %d)", ctx.Err(), count)
		case <-ticker.C:
		}
	}
	type jobRow struct {
		Kind     string `bun:"kind"`
		Queue    string `bun:"queue"`
		Priority int    `bun:"priority"`
		State    string `bun:"state"`
	}
	var jobs []jobRow
	if err := db.NewRaw(`SELECT kind,queue,priority,state FROM river_job ORDER BY id`).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].Kind != (MusicBrainzTTLSweepArgs{}).Kind() || jobs[0].Queue != PipelineDispatchQueue ||
		jobs[0].State != "completed" || jobs[1].Kind != (service.MusicBrainzTTLBackgroundArgs{}).Kind() ||
		jobs[1].Queue != persistence.MusicBrainzFetchQueue || jobs[1].Priority != 4 || jobs[1].State != "completed" {
		t.Fatalf("unexpected River jobs: %+v", jobs)
	}
	var succeeded, total int
	if err := db.NewRaw(`SELECT count(*) FILTER (WHERE state='succeeded'), count(*) FROM operation`).Scan(ctx, &succeeded, &total); err != nil {
		t.Fatal(err)
	}
	if total != 1 || succeeded != 1 {
		t.Fatalf("operations: %d succeeded of %d, want one succeeded", succeeded, total)
	}
	for id, before := range map[string]time.Time{dueID: due, freshID: now} {
		var checked time.Time
		if err := db.NewRaw(`SELECT last_successful_check_at FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, source.ID, id).Scan(ctx, &checked); err != nil {
			t.Fatal(err)
		}
		if (id == dueID && !checked.After(before)) || (id == freshID && !checked.Equal(before)) {
			t.Errorf("artist %s: checked %v before, %v after", id, before, checked)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 {
		t.Errorf("provider requests = %v, want exactly one direct lookup", requests)
	}
}

func TestMusicBrainzTTLArtistCycleRetriesOnlyFailedBrowsePostgreSQL(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const release = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	var cards, browses atomic.Int32
	var browseHealthy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/ws/2/artist/"+artist {
			cards.Add(1)
			fmt.Fprintf(w, `{"id":%q,"name":"Artist","sort-name":"Artist","genres":[]}`, artist)
			return
		}
		browses.Add(1)
		if !browseHealthy.Load() {
			http.Error(w, "temporary", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"release-count":1,"release-offset":0,"releases":[{"id":%q,"title":"Release"}]}`, release)
	}))
	defer server.Close()
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	source, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(-time.Duration(settings.DefaultMusicBrainzMetadataTTLHours+1) * time.Hour).Truncate(time.Microsecond)
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'artist',?,0,0,1,?)`, source.ID, source.ProviderID, artist, due); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?,?,1,?,?::jsonb,?::jsonb,1,?)`, source.ID, source.ProviderID, source.ConfigurationIdentity, artist, due, `["`+release+`"]`, `[{"release_id":"`+release+`","title":"Release"}]`, due); err != nil {
		t.Fatal(err)
	}
	worker := NewProviderFetchWorker(fetch, nil)
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fetch.WithDurableOperations(repo, client)
	worker.operations = service.NewOperationsWithRiver(repo, client)
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	sweep := service.NewMusicBrainzTTLSweep(fetch, repo, client)
	if err := sweep.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	waitStates := func(succeeded, failed int) {
		t.Helper()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			var successCount, failedCount int
			if err := db.NewRaw(`SELECT count(*) FILTER (WHERE state='succeeded'), count(*) FILTER (WHERE state='failed') FROM operation`).Scan(ctx, &successCount, &failedCount); err != nil {
				t.Fatal(err)
			}
			if successCount == succeeded && failedCount == failed {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for operations: success=%d failed=%d: %v", successCount, failedCount, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	waitStates(1, 1)
	failedBrowseRequests := browses.Load()
	if cards.Load() != 1 || failedBrowseRequests == 0 {
		t.Fatalf("initial requests: card=%d browse=%d", cards.Load(), failedBrowseRequests)
	}
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, ArtistMBID: artist}
	snapshot, err := cache.ReadArtistDiscography(ctx, key)
	if err != nil || snapshot == nil || !snapshot.LastVerifiedAt.Equal(due) || snapshot.ContentRevision != 1 || len(snapshot.ReleaseKeys) != 1 || snapshot.ReleaseKeys[0] != release {
		t.Fatalf("failed browse changed accepted snapshot: %+v, %v", snapshot, err)
	}
	if err := sweep.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if cards.Load() != 1 || browses.Load() != failedBrowseRequests {
		t.Fatalf("fresh/cooling cycle fetched: card=%d browse=%d", cards.Load(), browses.Load())
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_ttl_cooldown SET cooldown_until=clock_timestamp()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	browseHealthy.Store(true)
	if err := sweep.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	waitStates(2, 1)
	snapshot, err = cache.ReadArtistDiscography(ctx, key)
	if err != nil || snapshot == nil || !snapshot.LastVerifiedAt.After(due) || snapshot.ContentRevision != 1 || len(snapshot.ReleaseKeys) != 1 || snapshot.ReleaseKeys[0] != release {
		t.Fatalf("successful retry snapshot: %+v, %v", snapshot, err)
	}
	if cards.Load() != 1 || browses.Load() != failedBrowseRequests+1 {
		t.Fatalf("retry requests: card=%d browse=%d", cards.Load(), browses.Load())
	}
}
