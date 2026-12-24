//go:build integration

package service_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/jobfixture"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLibraryRecordingReplayRejectsRotatedConfiguration(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"created":"2026-01-02T03:04:05Z","count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-000000000001","title":"First"}]}`)
	}))
	defer server.Close()
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	client, pool, err := jobfixture.PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, jobs.NewProviderFetchWorker(fetch, nil))
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fetch.WithDurableOperations(repo, client)
	operations := service.NewOperationsWithRiver(repo, client)
	enqueue := func() *persistence.Operation {
		t.Helper()
		op, err := fetch.PrepareOperation(ctx, "recording_search", "first", 0, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateOperationAndEnqueue(ctx, op, client, service.ProviderFetchOperationArgs{OperationID: op.ID}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		return op
	}
	op := enqueue()
	deliver := func() {
		t.Helper()
		if err := fetch.ExecuteDurableOperation(ctx, operations, op.ID, *op.RiverJobID); err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		t.Helper()
		if _, err := db.NewRaw(`UPDATE operation SET state='running',finished_at=NULL,provider_delivery_claimed_at=NULL WHERE id=?`, op.ID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	deliver()
	first, err := repo.GetOperation(ctx, op.ID)
	if err != nil || first.State != "succeeded" {
		t.Fatalf("initial delivery: operation=%+v requests=%d err=%v", first, requests.Load(), err)
	}
	reset()
	deliver()
	current, err := repo.GetOperation(ctx, op.ID)
	if err != nil || current.State != "succeeded" || current.Stage != "provider_result_reused" {
		t.Fatalf("current replay: operation=%+v err=%v", current, err)
	}
	archived := op.ID
	if err := repo.DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetOperation(ctx, archived); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("recording search history still present: %v", err)
	}
	search := service.NewLibraryRecordingSearch(fetch, persistence.NewSetupManagerRepository(db), persistence.NewLibraryRepository(db))
	page, err := search.Result(ctx, archived)
	if err != nil || page.OperationID != archived || page.Limit != 1 || len(page.Items) != 1 || page.Items[0].Title != "First" || requests.Load() != 1 {
		t.Fatalf("reopened search: %+v requests=%d err=%v", page, requests.Load(), err)
	}

	// A new discovery owns a fresh snapshot. Only replay reuses it.
	op = enqueue()
	deliver()
	reset()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL+"/changed"); err != nil {
		t.Fatal(err)
	}
	if _, err := search.Result(ctx, archived); !errors.Is(err, service.ErrLibraryRecordingSearchConfigurationChanged) {
		t.Fatalf("archived search after rotation: %v", err)
	}
	deliver()
	stale, err := repo.GetOperation(ctx, op.ID)
	if err != nil || stale.State != "failed" {
		t.Fatalf("stale replay: operation=%+v err=%v", stale, err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests=%d; replay must not fetch again", requests.Load())
	}
}
