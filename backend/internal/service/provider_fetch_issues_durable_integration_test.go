//go:build integration

package service_test

import (
	"context"
	"net/http"
	"strings"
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
	t.Parallel()
	const mbid = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	transport := service.MusicBrainzTestTransport(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", service.MusicBrainzTestURL); err != nil {
		t.Fatal(err)
	}
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil), cache)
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
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=?,
		metadata=metadata || '{"fixture":"keep"}'::jsonb WHERE id=?`, attemptedAt, jobID); err != nil {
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
	var hasDiagnostic bool
	err = db.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?)`, operation.ID).Scan(ctx, &hasDiagnostic)
	if err != nil || hasDiagnostic {
		t.Fatalf("direct execution recorded an exact River diagnostic: exists=%v, err=%v", hasDiagnostic, err)
	}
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

	for _, commit := range []bool{true, false} {
		name := "rollback"
		if commit {
			name = "commit"
		}
		if !t.Run(name, func(t *testing.T) {
			writer, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			var writerPID int
			if err := writer.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&writerPID); err != nil {
				t.Fatal(err)
			}
			result, err := writer.ExecContext(ctx, `UPDATE river_job SET attempted_at=? WHERE id=? AND attempted_at=?`, attemptedAt.Add(time.Second), jobID, attemptedAt)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("concurrent execution change affected %d rows: %v", n, err)
			}
			stamped, cancel := context.WithTimeout(deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
				JobID: jobID, Attempt: 1, AttemptedAt: attemptedAt,
			}), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- fetch.ExecuteDurableOperationDelivery(stamped, operations, operation.ID, jobID, 1, 1) }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				var blocked bool
				err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname=current_database() AND wait_event_type='Lock'
				AND ?=ANY(pg_blocking_pids(pid)) AND query ILIKE '%UPDATE%river_job%')`, writerPID).Scan(ctx, &blocked)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("delivery returned before blocked River write: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("delivery did not block on River write")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if commit {
				err = writer.Commit()
			} else {
				err = writer.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
			err = <-done
			if commit {
				if err == nil {
					t.Fatal("stale delivery settled after concurrent execution change committed")
				}
				assertUnsettled(t)
				var hasDiagnostic, hasOutput bool
				err = db.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?),
				EXISTS (SELECT 1 FROM river_job WHERE id=? AND metadata->'output' IS NOT NULL)`, operation.ID, jobID).Scan(ctx, &hasDiagnostic, &hasOutput)
				if err != nil || hasDiagnostic || hasOutput {
					t.Fatalf("stale delivery left diagnostic/output: %v/%v, %v", hasDiagnostic, hasOutput, err)
				}
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET attempted_at=? WHERE id=?`, attemptedAt, jobID); err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatalf("exact execution did not settle after concurrent change rolled back: %v", err)
			}
		}) {
			return
		}
	}
	observed, err := operations.Get(ctx, operation.ID)
	if err != nil || observed == nil || observed.State != "failed" || observed.Stage != "provider_entity_not_found" {
		t.Fatalf("operation after successful retry: %+v, %v", observed, err)
	}
	issue, err := cache.GetMusicBrainzLookupIssue(ctx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, "release", mbid)
	if err != nil || issue == nil || issue.Status != persistence.MusicBrainzLookupNotFound {
		t.Fatalf("stored issue after successful retry: %+v, %v", issue, err)
	}
	err = db.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?)`, operation.ID).Scan(ctx, &hasDiagnostic)
	if err != nil || !hasDiagnostic {
		t.Fatalf("exact execution diagnostic: exists=%v, err=%v", hasDiagnostic, err)
	}
	var output string
	if err := db.NewRaw(`SELECT COALESCE(metadata->'output','null'::jsonb)::text FROM river_job
		WHERE id=? AND metadata->>'fixture'='keep'`, jobID).Scan(ctx, &output); err != nil {
		t.Fatal(err)
	}
	decoded, valid := deliverydiagnostic.DecodeOutput([]byte(output), attemptedAt, 1)
	if !valid || !decoded.Failed || strings.Contains(output, service.MusicBrainzTestURL) || strings.Contains(output, mbid) {
		t.Fatalf("missing or unsafe River output: %s", output)
	}
}
