//go:build integration

package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestGenreCatalogStopsObsoleteTraversalBeforeNextHTTP(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) != 1 {
			t.Error("genre traversal made another request after configuration changed")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := registry.SetMusicBrainzConfig(r.Context(), "self-hosted", "https://new.example.test"); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		genres := make([]map[string]string, genreCatalogPageSize)
		for i := range genres {
			genres[i] = map[string]string{"id": uuid.NewString(), "name": "Genre"}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"genre-count": len(genres) + 1, "genre-offset": 0, "genres": genres}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE genre_catalog SET items='["accepted"]'::jsonb WHERE singleton=true`); err != nil {
		t.Fatal(err)
	}
	operations := persistence.NewSetupManagerRepository(db)
	repository := persistence.NewGenreCatalogRepository(db, operations)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnqueueRefresh(ctx, client); err != nil {
		t.Fatal(err)
	}
	state, err := repository.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalog := NewGenreCatalogService(repository, registry, NewProviderFactory(registry, nil, nil, server.Client(), nil))
	request := state.RefreshRequest
	if err := catalog.RefreshDelivery(ctx, request.OperationID, request.JobID); err == nil || !strings.Contains(err.Error(), "configuration changed") {
		t.Fatalf("obsolete traversal error = %v", err)
	}
	state, err = repository.State(ctx)
	if err != nil || string(state.Items) != `["accepted"]` || requests.Load() != 1 {
		t.Fatalf("cached catalog=%s requests=%d error=%v", state.Items, requests.Load(), err)
	}
}

func TestGenreCatalogCommitsFailureDiagnosticOnlyForExactDelivery(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		switch requests.Add(1) {
		case 3:
			_, _ = w.Write([]byte(`{"error":"unavailable","genre-count":0,"genre-offset":0,"genres":[]}`))
		case 4:
			_, _ = w.Write([]byte(`{"genre-count":1,"genre-offset":0,"genres":[{"id":"x12345678-1234-4234-8234-123456789abcy","name":"Rock"}]}`))
		}
	}))
	defer server.Close()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	operations := persistence.NewSetupManagerRepository(db)
	repository := persistence.NewGenreCatalogRepository(db, operations)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnqueueRefresh(ctx, client); err != nil {
		t.Fatal(err)
	}
	state, err := repository.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	request := state.RefreshRequest
	attemptedAt := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state='running', queue=$1, attempt=1, attempted_at=$2 WHERE id=$3`,
		persistence.MusicBrainzFetchQueue, attemptedAt, request.JobID); err != nil {
		t.Fatal(err)
	}
	catalog := NewGenreCatalogService(repository, registry, NewProviderFactory(registry, nil, nil, server.Client(), nil))

	stamp := deliverydiagnostic.ExecutionStamp{JobID: request.JobID, Attempt: 1, AttemptedAt: attemptedAt.Add(-time.Second)}
	staleCtx, staleOutcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, stamp))
	if err := catalog.RefreshDelivery(staleCtx, request.OperationID, request.JobID); !errors.Is(err, musicbrainz.ErrEmptyResponse) {
		t.Fatalf("stale delivery did not return the original failure: %v", err)
	}
	if _, reported := staleOutcome(); reported {
		t.Fatal("rolled-back failure was reported")
	}
	operation, err := operations.GetOperation(ctx, request.OperationID)
	if err != nil || operation.State != "running" {
		t.Fatalf("operation after stale delivery = %+v, err=%v", operation, err)
	}
	state, err = repository.State(ctx)
	if err != nil || state.RefreshRequest.Status != "running" || state.LastError != nil {
		t.Fatalf("catalog after stale delivery = %+v, err=%v", state, err)
	}

	stamp.AttemptedAt = attemptedAt
	currentCtx, currentOutcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, stamp))
	if err := catalog.RefreshDelivery(currentCtx, request.OperationID, request.JobID); !errors.Is(err, musicbrainz.ErrEmptyResponse) {
		t.Fatalf("current delivery did not return the original failure: %v", err)
	}
	facts, reported := currentOutcome()
	if !reported || !deliverydiagnostic.FailureWasPersisted(currentCtx) || facts.Reason != "empty_response" || facts.Impact != deliverydiagnostic.ImpactFailed {
		t.Fatalf("committed outcome = %+v, reported=%v", facts, reported)
	}
	var persisted []byte
	if err := db.DB.QueryRowContext(ctx, `SELECT facts FROM operation_delivery_diagnostic
		WHERE operation_id=$1 AND operation_attempt=1 AND river_job_id=$2 AND river_attempt=1 AND river_attempted_at=$3
			AND business_failed AND terminal_failure`, request.OperationID, request.JobID, attemptedAt).Scan(&persisted); err != nil {
		t.Fatalf("read exact terminal diagnostic: %v", err)
	}
	var persistedFacts deliverydiagnostic.Facts
	if err := json.Unmarshal(persisted, &persistedFacts); err != nil || persistedFacts != facts {
		t.Fatalf("persisted outcome = %+v, want %+v, err=%v", persistedFacts, facts, err)
	}
	operation, err = operations.GetOperation(ctx, request.OperationID)
	if err != nil || operation.State != "failed" {
		t.Fatalf("operation after current delivery = %+v, err=%v", operation, err)
	}
	state, err = repository.State(ctx)
	if err != nil || state.RefreshRequest.Status != "finished" || state.LastError == nil {
		t.Fatalf("catalog after current delivery = %+v, err=%v", state, err)
	}

	stamp.Attempt++
	stamp.AttemptedAt = attemptedAt.Add(time.Second)
	if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET attempt=$1, attempted_at=$2 WHERE id=$3`,
		stamp.Attempt, stamp.AttemptedAt, request.JobID); err != nil {
		t.Fatal(err)
	}
	retryCtx, retryOutcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, stamp))
	if err := catalog.RefreshDelivery(retryCtx, request.OperationID, request.JobID); err != nil {
		t.Fatalf("retry was not a no-op: %v", err)
	}
	if _, reported := retryOutcome(); reported || requests.Load() != 2 {
		t.Fatalf("retry reported=%v, total HTTP requests=%d", reported, requests.Load())
	}

	// Each independent refresh must commit its own failure and preserve
	// the catalog, both for a provider error and a malformed genre UUID.
	const accepted = `[{"id":"11111111-1111-4111-8111-111111111111","source_name":"folk","name":"Folk"}]`
	if _, err := db.ExecContext(ctx, `UPDATE genre_catalog SET items=?::jsonb WHERE singleton`, accepted); err != nil {
		t.Fatal(err)
	}
	for _, wantRequests := range []int32{3, 4} {
		if err := repository.EnqueueRefresh(ctx, client); err != nil {
			t.Fatal(err)
		}
		state, err = repository.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		request = state.RefreshRequest
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running', queue=?, attempt=1, attempted_at=clock_timestamp() WHERE id=?`,
			persistence.MusicBrainzFetchQueue, request.JobID); err != nil {
			t.Fatal(err)
		}
		job, err := client.JobGet(ctx, request.JobID)
		if err != nil {
			t.Fatal(err)
		}
		stamp = deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt}
		delivery := persistence.MusicBrainzDeliveryContext(deliverydiagnostic.WithExecutionStamp(ctx, stamp), db, client, job,
			&persistence.GenreCatalogRefreshArgs{OperationID: request.OperationID})
		if err := catalog.RefreshDelivery(delivery, request.OperationID, job.ID); !errors.Is(err, musicbrainz.ErrInvalidResponse) {
			t.Fatalf("invalid genre page: %v", err)
		}
		if requests.Load() != wantRequests {
			t.Fatalf("refresh sent %d total requests, want %d", requests.Load(), wantRequests)
		}
		var failed bool
		if err := db.NewRaw(`SELECT d.state='failed' AND d.reason='invalid_response' AND d.status=200 AND d.attempts=1
			AND d.payload IS NULL AND o.state='failed' AND g.refresh_status='finished' AND g.items=?::jsonb
			FROM provider_musicbrainz_delivery d JOIN operation o ON o.river_job_id=d.job_id
			JOIN genre_catalog g ON g.refresh_operation_id=o.id WHERE d.job_id=?`, accepted, job.ID).Scan(ctx, &failed); err != nil || !failed {
			t.Fatalf("genre failure did not retain the last catalog: failed=%v err=%v", failed, err)
		}
		if err := catalog.RefreshDelivery(ctx, request.OperationID, job.ID); err != nil || requests.Load() != wantRequests {
			t.Fatalf("duplicate genre delivery: requests=%d error=%v", requests.Load(), err)
		}
	}
}
