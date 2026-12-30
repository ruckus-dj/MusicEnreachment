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
	t.Parallel()
	const release = "33333333-3333-4333-8333-333333333333"
	const dueID = "11111111-1111-4111-8111-111111111111"
	const freshID = "22222222-2222-4222-8222-222222222222"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var mu sync.Mutex
	var requests, offsets []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws/2/recording" && r.URL.Query().Get("release") == release {
			offset := r.URL.Query().Get("offset")
			mu.Lock()
			offsets = append(offsets, offset)
			mu.Unlock()
			if offset == "0" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"recording-count":2,"recording-offset":0,"recordings":[{"id":%q,"title":"Track","length":null,"artist-credit":[],"genres":[],"isrcs":[],"relations":[]}]}`, dueID)
				return
			}
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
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
		river.AddWorker(workers, NewProviderCatalogEntityWorker(fetch))
	}, NewMusicBrainzTTLSweepPeriodicJob())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fetch.WithDurableOperations(repo, client)
	sweepWorker.sweeper = service.NewMusicBrainzTTLSweep(fetch, repo, client)
	fetchWorker.operations = service.NewOperationsWithRiver(repo, client)
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)

	// RunOnStart must complete both jobs before the next minute tick.
	waitForTTLJobs(t, ctx, events, 2)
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
	if len(requests) != 1 {
		t.Errorf("provider requests = %v, want exactly one direct lookup", requests)
	}
	mu.Unlock()

	// The first page and its successor must share a claim. Even after River
	// closes the second page, the same due pair only qualifies for direct work.
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}
	targets := []string{dueID, freshID}
	for _, id := range targets {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,'recording',?,0,0,1,?)`, source.ID, source.ProviderID, id, due); err != nil {
			t.Fatal(err)
		}
	}
	tracks := fmt.Sprintf(`{"media":[],"normalized_tracks":[{"recording_provider_key":%q},{"recording_provider_key":%q}]}`, dueID, freshID)
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at,complete,fields,field_evidence)
		VALUES (?,?,'release',?,3,1,1,?,true,?::jsonb,
			'{"__tracks":{"authority":3,"fetch_order":1},"media":{"authority":3,"fetch_order":1},"normalized_tracks":{"authority":3,"fetch_order":1}}')`,
		source.ID, source.ProviderID, release, now, tracks); err != nil {
		t.Fatal(err)
	}
	cancelled, unsubscribeCancelled := client.Subscribe(river.EventKindJobCancelled, river.EventKindJobFailed)
	defer unsubscribeCancelled()
	if err := cache.EnqueueDueRecordingBrowse(ctx, client, scope, release, targets); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-cancelled:
		if event == nil || event.Job == nil || event.Job.State != "cancelled" || event.Job.Attempt != 1 {
			t.Fatalf("unexpected TTL browse outcome %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("TTL browse did not settle on HTTP 401")
	}
	mu.Lock()
	if len(offsets) != 2 || offsets[0] != "0" || offsets[1] != "1" {
		t.Errorf("unexpected TTL browse offsets %v", offsets)
	}
	mu.Unlock()
	eligible, err := cache.TTLRecordingBrowseTargets(ctx, scope, release, targets)
	if err != nil || len(eligible) != 0 {
		t.Fatalf("terminal browse reappeared: %v %v", eligible, err)
	}
	candidates, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity,
		time.Duration(settings.DefaultMusicBrainzMetadataTTLHours)*time.Hour, now, 10)
	if err != nil || len(candidates) != 2 || candidates[0].Kind != "recording" || candidates[1].Kind != "recording" {
		t.Fatalf("independent direct lookups lost: %v %v", candidates, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=2
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, release); err != nil {
		t.Fatal(err)
	}
	eligible, err = cache.TTLRecordingBrowseTargets(ctx, scope, release, targets)
	if err != nil || len(eligible) != 2 {
		t.Fatalf("new release version suppressed: %v %v", eligible, err)
	}
}

func TestMusicBrainzTTLArtistCycleRetriesOnlyFailedBrowsePostgreSQL(t *testing.T) {
	t.Parallel()
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const release = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	var cards, browses atomic.Int32
	var browseHealthy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if isArtistCardRequest(t, r, artist) {
			cards.Add(1)
			fmt.Fprintf(w, `{"id":%q,"name":"Artist","sort-name":"Artist","genres":[]}`, artist)
			return
		}
		browses.Add(1)
		if !browseHealthy.Load() {
			w.Header().Set("Retry-After", "0")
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
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	sweep := service.NewMusicBrainzTTLSweep(fetch, repo, client)
	if err := sweep.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	checkStates := func(succeeded, failed int) {
		t.Helper()
		var successCount, failedCount int
		if err := db.NewRaw(`SELECT count(*) FILTER (WHERE state='succeeded'), count(*) FILTER (WHERE state='failed') FROM operation`).Scan(ctx, &successCount, &failedCount); err != nil {
			t.Fatal(err)
		}
		if successCount != succeeded || failedCount != failed {
			t.Fatalf("operations: succeeded=%d failed=%d, want %d/%d", successCount, failedCount, succeeded, failed)
		}
	}
	waitForTTLJobs(t, ctx, events, 2)
	checkStates(1, 1)
	failedBrowseRequests := browses.Load()
	if cards.Load() != 1 || failedBrowseRequests != 1 {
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
	waitForTTLJobs(t, ctx, events, 1)
	checkStates(2, 1)
	snapshot, err = cache.ReadArtistDiscography(ctx, key)
	if err != nil || snapshot == nil || !snapshot.LastVerifiedAt.After(due) || snapshot.ContentRevision != 1 || len(snapshot.ReleaseKeys) != 1 || snapshot.ReleaseKeys[0] != release {
		t.Fatalf("successful retry snapshot: %+v, %v", snapshot, err)
	}
	if cards.Load() != 1 || browses.Load() != failedBrowseRequests+1 {
		t.Fatalf("retry requests: card=%d browse=%d", cards.Load(), browses.Load())
	}
}

// Subscribe before startup so fast deliveries cannot race the assertions.
// The operation and job rows below each wait are authoritative.
func waitForTTLJobs(t *testing.T, ctx context.Context, events <-chan *river.Event, count int) {
	t.Helper()
	for range count {
		select {
		case event := <-events:
			if event == nil || event.Job == nil {
				t.Fatal("missing TTL job event")
			}
		case <-ctx.Done():
			t.Fatalf("waiting for TTL jobs: %v", ctx.Err())
		}
	}
}
