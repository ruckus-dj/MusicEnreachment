//go:build integration

package jobs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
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
			(MusicBrainzTTLSweepArgs{}).Kind(), (service.ProviderFetchOperationArgs{}).Kind()).Scan(ctx, &count); err != nil {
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
		jobs[0].State != "completed" || jobs[1].Kind != (service.ProviderFetchOperationArgs{}).Kind() ||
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
