//go:build integration

package service_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/jobfixture"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzLookupIssueSettlesDurableFailureAtomicallyPostgreSQL(t *testing.T) {
	const mbid = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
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
	operation, err := fetch.StartProviderOperation(ctx, "release_lookup", mbid, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	jobID := *operation.RiverJobID
	attemptedAt := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `ALTER TABLE operation ADD CONSTRAINT fixture_issue_unwritable CHECK (stage <> 'provider_entity_not_found')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=? WHERE id=?`, attemptedAt, jobID); err != nil {
		t.Fatal(err)
	}
	if err := fetch.ExecuteDurableOperation(ctx, operations, operation.ID, jobID); err == nil {
		t.Fatal("delivery settled despite failing the terminal update")
	}
	assertUnsettled := func(t *testing.T) {
		t.Helper()
		observed, err := operations.Get(ctx, operation.ID)
		if err != nil || observed == nil || observed.State != "running" {
			t.Fatalf("operation after issue write failure: %+v, %v", observed, err)
		}
		issue, err := cache.GetMusicBrainzLookupIssue(ctx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, "release", mbid)
		if err != nil || issue != nil {
			t.Fatalf("issue survived failed terminal update: %+v, %v", issue, err)
		}
	}
	assertUnsettled(t)
	if _, err := db.ExecContext(ctx, `ALTER TABLE operation DROP CONSTRAINT fixture_issue_unwritable`); err != nil {
		t.Fatal(err)
	}
	stale := deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
		JobID: jobID, Attempt: 1, AttemptedAt: attemptedAt.Add(-time.Second),
	})
	if err := fetch.ExecuteDurableOperationDelivery(stale, operations, operation.ID, jobID, 1, 1); err == nil {
		t.Fatal("delivery settled with the right attempt but a stale execution timestamp")
	}
	assertUnsettled(t)

	t.Run("River row contention", func(t *testing.T) {
		lock, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Rollback() }()
		if _, err := lock.ExecContext(ctx, `SELECT id FROM river_job WHERE id=? FOR UPDATE`, jobID); err != nil {
			t.Fatal(err)
		}
		stamped, cancel := context.WithTimeout(deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
			JobID: jobID, Attempt: 1, AttemptedAt: attemptedAt,
		}), 3*time.Second)
		defer cancel()
		if err := fetch.ExecuteDurableOperationDelivery(stamped, operations, operation.ID, jobID, 1, 1); deliverydiagnostic.SQLStateOf(err) != "55P03" {
			t.Fatalf("delivery error = %v, want immediate lock_not_available", err)
		}
		assertUnsettled(t)
	})

	if err := fetch.ExecuteDurableOperation(ctx, operations, operation.ID, jobID); err != nil {
		t.Fatal(err)
	}
	observed, err := operations.Get(ctx, operation.ID)
	if err != nil || observed == nil || observed.State != "failed" || observed.Stage != "provider_entity_not_found" {
		t.Fatalf("operation after successful retry: %+v, %v", observed, err)
	}
	issue, err := cache.GetMusicBrainzLookupIssue(ctx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, "release", mbid)
	if err != nil || issue == nil || issue.Status != persistence.MusicBrainzLookupNotFound {
		t.Fatalf("stored issue after successful retry: %+v, %v", issue, err)
	}
	var hasDiagnostic bool
	err = db.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?)`, operation.ID).Scan(ctx, &hasDiagnostic)
	if err != nil || hasDiagnostic {
		t.Fatalf("direct execution recorded an exact River diagnostic: exists=%v, err=%v", hasDiagnostic, err)
	}
}
