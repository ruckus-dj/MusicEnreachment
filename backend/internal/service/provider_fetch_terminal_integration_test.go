//go:build integration

package service_test

import (
	"context"
	"net/http"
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

func TestArtistDiscographyTerminalDiagnosticRollbackAndRedeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	for _, tt := range []struct {
		name     string
		ttl      bool
		sqlState string
	}{
		{name: "foreground diagnostic write failure", sqlState: "23514"},
		{name: "TTL superseded River execution", ttl: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			transport := service.MusicBrainzTestTransport(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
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
			operation, err := fetch.PrepareOperation(ctx, "artist_discography", artist, 0, 100, false)
			if err != nil {
				t.Fatal(err)
			}
			args := service.ProviderFetchOperationArgs{OperationID: operation.ID, Discography: true}
			if err := repo.CreateOperationAndEnqueue(ctx, operation, client, args, nil); err != nil {
				t.Fatal(err)
			}
			jobID := *operation.RiverJobID
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			if tt.ttl {
				// The TTL sweep uses the same compound args on the TTL route.
				exec(`UPDATE river_job SET kind=? WHERE id=?`, persistence.MusicBrainzTTLBackgroundJobKind, jobID)
				exec(`UPDATE operation SET input_snapshot=input_snapshot || '{"ttl_refresh":true}'::jsonb WHERE id=?`, operation.ID)
				due := time.Now().Add(-time.Duration(settings.DefaultMusicBrainzMetadataTTLHours+1) * time.Hour)
				exec(`INSERT INTO provider_artist_discography
					(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
					SELECT id,provider_id,configuration_identity,?,0,?,'[]','[]',1,? FROM provider_source WHERE id=?`,
					artist, due, due, operation.ProviderSourceID)
			}
			attemptedAt := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
			deliver := func(attempt int, at time.Time) (error, bool) {
				t.Helper()
				stamped, cancel := context.WithTimeout(deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
					JobID: jobID, Attempt: attempt, AttemptedAt: at,
				}), 4*time.Second)
				defer cancel()
				stamped, _ = deliverydiagnostic.WithOutcome(stamped)
				err := fetch.ExecuteDurableOperationDelivery(stamped, operations, operation.ID, jobID, attempt, 3)
				return err, deliverydiagnostic.FailureWasPersisted(stamped)
			}

			exec(`UPDATE river_job SET state='running',attempt=1,attempted_at=? WHERE id=?`, attemptedAt, jobID)
			if tt.ttl {
				// A snooze can reuse the attempt number, not the execution time.
				// Displace it only after the running transition has matched.
				exec(`CREATE FUNCTION restart_after_running() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN
						NEW.attempted_at := NEW.attempted_at + interval '1 millisecond';
						RETURN NEW;
					END $$`)
				exec(`CREATE TRIGGER restart_after_running BEFORE UPDATE OF metadata ON river_job
					FOR EACH ROW WHEN (NEW.metadata#>>'{melotrove_provider_transition,state}'='running'
						AND OLD.metadata->'melotrove_provider_transition' IS NULL)
					EXECUTE FUNCTION restart_after_running()`)
				err, committed := deliver(1, attemptedAt)
				exec(`DROP TRIGGER restart_after_running ON river_job`)
				if err == nil || committed {
					t.Fatalf("superseded delivery: err=%v committed=%v", err, committed)
				}
			} else {
				exec(`ALTER TABLE operation_delivery_diagnostic ADD CONSTRAINT fixture_diagnostic_unwritable CHECK (false)`)
				err, committed := deliver(1, attemptedAt)
				if deliverydiagnostic.SQLStateOf(err) != tt.sqlState || committed {
					t.Fatalf("unwritable diagnostic: err=%v committed=%v", err, committed)
				}
				exec(`ALTER TABLE operation_delivery_diagnostic DROP CONSTRAINT fixture_diagnostic_unwritable`)
			}
			var output bool
			if err := db.NewRaw(`SELECT jsonb_exists(metadata,'output') FROM river_job WHERE id=?`, jobID).Scan(ctx, &output); err != nil || output {
				t.Fatalf("failed transaction left River output: output=%t err=%v", output, err)
			}
			current, err := repo.GetOperation(ctx, operation.ID)
			if err != nil || current.State != "running" || current.ProviderDeliveryClaimedAt != nil || current.ProviderExecutionEpoch != 2 {
				t.Fatalf("operation after failed terminal transaction: %+v, %v", current, err)
			}

			attemptedAt = attemptedAt.Add(time.Second)
			exec(`UPDATE river_job SET attempt=2,attempted_at=? WHERE id=?`, attemptedAt, jobID)
			if err, committed := deliver(2, attemptedAt); err != nil || !committed {
				t.Fatalf("immediate redelivery: err=%v committed=%v", err, committed)
			}
			current, err = repo.GetOperation(ctx, operation.ID)
			if err != nil || current.State != "failed" || current.ProviderExecutionEpoch != 3 {
				t.Fatalf("operation after redelivery: %+v, %v", current, err)
			}
			var count int
			err = db.NewRaw(`SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=? AND river_job_id=?
				AND river_attempt=2 AND river_attempted_at=? AND provider_execution_epoch=3 AND terminal_failure`, operation.ID, jobID, attemptedAt).Scan(ctx, &count)
			if err != nil || count != 1 {
				t.Fatalf("exact diagnostics after redelivery: count=%d err=%v", count, err)
			}
		})
	}
}
