//go:build integration

package jobs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// This baseline uses a real durable child and dependency, but manually invokes
// the worker. The transport is entirely synthetic; no provider is contacted.
func TestMatchingRiverDependencyBaselinePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	assertNoAddedRoutinesOrTriggers := testpostgres.CheckRoutineInventory(t, db)
	repository := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://provider.invalid"); err != nil {
		t.Fatal(err)
	}
	requests := 0
	transport := lookupRetryTransport(func(*http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			return nil, context.DeadlineExceeded
		}
		if requests > 2 {
			t.Fatal("unexpected extra provider dispatch")
		}
		body := `{"count":0,"offset":0,"created":"2026-01-02T00:00:00Z","artists":[]}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &ttlDiscardWorker{})
		river.AddWorker(workers, &terminalMatchingWakeWorker{})
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	assertNoAddedRoutinesOrTriggers("River worker preparation")
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil)
	fetch := service.NewProviderFetchService(registry, factory, persistence.NewProviderCacheRepository(db)).WithDurableOperations(repository, client)
	op, err := fetch.PrepareOperation(ctx, "artist_search", "artist:Fixture Artist", 0, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.CreateOperationAndEnqueue(ctx, op, client, service.ProviderFetchOperationArgs{OperationID: op.ID}, nil); err != nil {
		t.Fatal(err)
	}
	runID := insertMandatoryArtistSearchParent(t, ctx, db, op)
	worker := NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(repository, client))
	job := &river.Job[service.ProviderFetchOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1, MaxAttempts: 1}, Args: service.ProviderFetchOperationArgs{OperationID: op.ID}}

	check := func(wantOutcome string, wantWakes, wantAttempts int) {
		t.Helper()
		var obligations, deliveries, attempts int
		var outcome, runState string
		var exactChild bool
		err := db.NewRaw(`SELECT
			(SELECT count(DISTINCT (request_id, cache_key)) FROM matching_provider_dependency WHERE parent_run_id=?),
			(SELECT count(*) FROM matching_delivery WHERE run_id=?),
			(SELECT coalesce(terminal_outcome,'') FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=? AND cache_key=?),
			(SELECT mandatory_artist_search_attempts FROM operation WHERE id=?),
			(SELECT state FROM matching_run WHERE id=?),
			EXISTS (SELECT 1 FROM operation child JOIN river_job job ON job.id=child.river_job_id
				WHERE child.id=? AND child.river_job_id=? AND job.args=jsonb_build_object('operation_id',child.id::text))`,
			runID, runID, runID, op.ID, *op.ProviderCacheKey, op.ID, runID, op.ID, job.ID).Scan(ctx, &obligations, &deliveries, &outcome, &attempts, &runState, &exactChild)
		if err != nil || obligations != 1 || deliveries != wantWakes || outcome != wantOutcome || attempts != wantAttempts || requests != wantAttempts || runState != "waiting_provider" || !exactChild {
			t.Fatalf("dependency baseline: obligations=%d deliveries=%d outcome=%q attempts=%d requests=%d waiting=%t exact_child=%t error=%v", obligations, deliveries, outcome, attempts, requests, runState == "waiting_provider", exactChild, err)
		}
	}
	check("", 0, 0)
	if err := runProviderDelivery(t, ctx, db, client, worker, job); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
		t.Fatalf("transport failure did not hand off: %v", err)
	}
	next := readScanDispatchOperation(t, ctx, repository, op.ID)
	if next.RiverJobID == nil || *next.RiverJobID == job.ID || next.Attempt != op.Attempt {
		t.Fatalf("expected a successor for the same operation: %+v", next)
	}
	if err := worker.Work(ctx, job); err != nil {
		t.Fatalf("old delivery did not acknowledge its handoff: %v", err)
	}
	job.ID = *next.RiverJobID
	check("", 0, 1)
	if err := runProviderDelivery(t, ctx, db, client, worker, job); err == nil {
		t.Fatal("early delivery was accepted")
	}
	check("", 0, 1)
	makeProviderDeliveryDue(t, ctx, db, job.ID)
	if _, err := db.ExecContext(ctx, `UPDATE operation SET mandatory_artist_search_retry_at=clock_timestamp()-interval '1 second' WHERE id=?`, op.ID); err != nil {
		t.Fatal(err)
	}
	if err := runProviderDelivery(t, ctx, db, client, worker, job); err != nil {
		t.Fatal(err)
	}
	check("succeeded", 1, 2)
	if err := runProviderDelivery(t, ctx, db, client, worker, job); err != nil {
		t.Fatal(err)
	}
	check("succeeded", 1, 2)
	t.Log("baseline obligations=1 provider_dispatches=2 early_redelivery_dispatches=0 committed_wakes=1 terminal_redelivery_wakes=0")
}
