//go:build integration

package service_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/riverqueue/river"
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
	if _, err := db.ExecContext(ctx, `ALTER TABLE operation ADD CONSTRAINT fixture_issue_unwritable CHECK (stage <> 'provider_entity_not_found')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID); err != nil {
		t.Fatal(err)
	}
	if err := fetch.ExecuteDurableOperation(ctx, operations, operation.ID, jobID); err == nil {
		t.Fatal("delivery settled despite failing the terminal update")
	}
	observed, err := operations.Get(ctx, operation.ID)
	if err != nil || observed == nil || observed.State != "running" {
		t.Fatalf("operation after issue write failure: %+v, %v", observed, err)
	}
	issue, err := cache.GetMusicBrainzLookupIssue(ctx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, "release", mbid)
	if err != nil || issue != nil {
		t.Fatalf("issue survived failed terminal update: %+v, %v", issue, err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE operation DROP CONSTRAINT fixture_issue_unwritable`); err != nil {
		t.Fatal(err)
	}
	if err := fetch.ExecuteDurableOperation(ctx, operations, operation.ID, jobID); err != nil {
		t.Fatal(err)
	}
	observed, err = operations.Get(ctx, operation.ID)
	if err != nil || observed == nil || observed.State != "failed" || observed.Stage != "provider_entity_not_found" {
		t.Fatalf("operation after successful retry: %+v, %v", observed, err)
	}
	issue, err = cache.GetMusicBrainzLookupIssue(ctx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, "release", mbid)
	if err != nil || issue == nil || issue.Status != persistence.MusicBrainzLookupNotFound {
		t.Fatalf("stored issue after successful retry: %+v, %v", issue, err)
	}
}
