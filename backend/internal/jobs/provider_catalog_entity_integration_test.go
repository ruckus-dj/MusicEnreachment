//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCatalogEntityRepeatedRecordingRiverPostgreSQL(t *testing.T) {
	t.Parallel()
	const recording = "10000000-0000-4000-8000-000000000004"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/ws/2/recording/"+recording {
			t.Errorf("unexpected provider request: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Direct recording","releases":[],"artist-credit":[]}`, recording)
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	current, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := cache.ResolveMusicBrainzSource(ctx, current.Endpoint, current.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	// Both direct release responses contain embedded recording summaries. The
	// first has the same recording at two distinct track positions.
	for i, release := range []string{"10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"} {
		tracks := fmt.Sprintf(`{"id":"20000000-0000-4000-8000-%012d","position":1,"number":"1","title":"Track","recording":{"id":%q,"title":"Summary"}}`, i+1, recording)
		count := 1
		if i == 0 {
			tracks += fmt.Sprintf(`,{"id":"20000000-0000-4000-8000-000000000003","position":2,"number":"2","title":"Track again","recording":{"id":%q,"title":"Summary"}}`, recording)
			count++
		}
		payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Release","media":[{"position":1,"track-count":%d,"track-offset":0,"tracks":[%s]}]}`, release, count, tracks))
		graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: release, Raw: payload}})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+release, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now(), Revision: release, Payload: payload, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var origins int
	if err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_enrichment`).Scan(ctx, &origins); err != nil {
		t.Fatal(err)
	}
	if origins != 2 {
		t.Fatalf("accepted releases registered %d enrichment origins, want 2", origins)
	}
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewProviderCatalogEntityWorker(fetch))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cache.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent dispatch: %v", err)
		}
	}
	// A page can advance just one origin or position. Drain both releases and
	// their three positions before starting the worker.
	for i := 0; i < 8; i++ {
		if _, err := cache.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1); err != nil {
			t.Fatalf("dispatch page %d: %v", i, err)
		}
	}
	var jobID int64
	var count int
	if err := db.NewRaw(`SELECT count(*), COALESCE(min(id),0) FROM river_job
		WHERE kind='musicbrainz_catalog_entity_v1' AND args->>'entity_kind'='recording'
		AND args->>'mbid'=? AND state IN ('available','pending','running','retryable','scheduled')`, recording).Scan(ctx, &count, &jobID); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("active jobs for shared recording = %d, want 1", count)
	}
	var queue string
	var priority int
	if err := db.NewRaw(`SELECT queue, priority FROM river_job WHERE id=?`, jobID).Scan(ctx, &queue, &priority); err != nil {
		t.Fatal(err)
	}
	if queue != persistence.MusicBrainzFetchQueue || priority != 4 {
		t.Fatalf("catalog job queue=%q priority=%d, want %q priority 4", queue, priority, persistence.MusicBrainzFetchQueue)
	}
	events, stopEvents := client.Subscribe(river.EventKindJobCompleted)
	defer stopEvents()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	awaitRiverCompletion(t, ctx, events, jobID)
	var revision int64
	var direct bool
	if err := db.NewRaw(`SELECT content_revision, jsonb_exists(field_evidence, '__direct_recording_lookup')
		FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`,
		source.ID, recording).Scan(ctx, &revision, &direct); err != nil {
		t.Fatal(err)
	}
	if revision <= 0 || !direct || requests.Load() != 1 {
		t.Fatalf("recording revision=%d direct=%v requests=%d", revision, direct, requests.Load())
	}
	for i := 0; i < 8; i++ {
		if _, err := cache.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1); err != nil {
			t.Fatalf("post-accept dispatch page %d: %v", i, err)
		}
	}
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind='musicbrainz_catalog_entity_v1'
		AND args->>'entity_kind'='recording' AND args->>'mbid'=?`, recording).Scan(ctx, &count); err != nil {
		t.Fatal(err)
	}
	if count != 1 || requests.Load() != 1 {
		t.Fatalf("after accepted lookup jobs=%d requests=%d, want one each", count, requests.Load())
	}
}
