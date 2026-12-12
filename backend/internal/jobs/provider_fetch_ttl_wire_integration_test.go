//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestProviderFetchTTLWorkerRechecksAfterPermitPostgreSQL(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			fmt.Fprint(w, "hold")
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"title":"Fixture","media":[]}`, id)
	}))
	defer server.Close()
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	pool := providerpool.New(1, 0)
	httpClient := musicbrainz.NewGovernedHTTPClientWithSelfHostedPool(nil, pool)
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, httpClient, nil), cache)
	client, dbPool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewProviderFetchWorker(fetch, nil))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbPool.Close()
	fetch.WithDurableOperations(repo, client)
	worker := NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(repo, client))
	deliver := func(op *persistence.Operation) error {
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID); err != nil {
			return err
		}
		return worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: &rivertype.JobRow{ID: *op.RiverJobID}, Args: service.ProviderFetchOperationArgs{OperationID: op.ID},
		})
	}
	initial, err := fetch.StartProviderOperation(ctx, "release_lookup", id, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := deliver(initial); err != nil {
		t.Fatal(err)
	}
	ttl := time.Duration(settings.DefaultMusicBrainzMetadataTTLHours) * time.Hour
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, time.Now().Add(-ttl-time.Minute), *initial.ProviderSourceID, id); err != nil {
		t.Fatal(err)
	}
	op, err := fetch.PrepareOperation(ctx, "release_lookup", id, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var intent map[string]any
	if err := json.Unmarshal(op.InputSnapshot, &intent); err != nil {
		t.Fatal(err)
	}
	intent["ttl_refresh"] = true
	op.InputSnapshot, err = json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	admission, err := repo.AdmitMusicBrainzTTL(ctx, op, client, service.ProviderFetchOperationArgs{OperationID: op.ID}, ttl, time.Now(), 4)
	if err != nil || admission.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("admission: %+v, %v", admission, err)
	}
	held, err := httpClient.Get(server.URL + "/hold")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Body.Close()
	done := make(chan error, 1)
	go func() { done <- deliver(admission.Operation) }()
	for {
		_, _, waiting := pool.Usage()
		if waiting > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("delivery did not wait for permit: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	var generation int64
	if err := db.NewRaw(`SELECT generation FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, *op.ProviderSourceID, *op.ProviderCacheKey).Scan(ctx, &generation); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES (?,?) ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, settings.MusicBrainzMetadataTTLHoursKey, fmt.Sprint(settings.DefaultMusicBrainzMetadataTTLHours+1)); err != nil {
		t.Fatal(err)
	}
	held.Body.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	finished, err := repo.GetOperation(ctx, op.ID)
	if err != nil || finished.State != "succeeded" || finished.Stage != "provider_cache_fresh" {
		t.Fatalf("operation=%+v err=%v", finished, err)
	}
	var after int64
	if err := db.NewRaw(`SELECT generation FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, *op.ProviderSourceID, *op.ProviderCacheKey).Scan(ctx, &after); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 || after != generation {
		t.Fatalf("no-wire refresh: requests=%d generation=%d->%d", requests.Load(), generation, after)
	}
	// A source-row owner can accept newer evidence after the worker reaches the
	// transport but before it acquires the reservation lock.
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name=?`, fmt.Sprint(settings.DefaultMusicBrainzMetadataTTLHours), settings.MusicBrainzMetadataTTLHoursKey); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, time.Now().Add(-ttl-time.Minute), *initial.ProviderSourceID, id); err != nil {
		t.Fatal(err)
	}
	second, err := fetch.PrepareOperation(ctx, "release_lookup", id, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	second.InputSnapshot = op.InputSnapshot
	admission, err = repo.AdmitMusicBrainzTTL(ctx, second, client, service.ProviderFetchOperationArgs{OperationID: second.ID}, ttl, time.Now(), 4)
	if err != nil || admission.Status != persistence.MusicBrainzTTLAdmitted {
		t.Fatalf("second admission: %+v, %v", admission, err)
	}
	ticket, err := cache.BeginRefresh(ctx, *initial.ProviderSourceID, *initial.ProviderCacheKey, *initial.ProviderConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	generation = ticket.Generation
	raw := []byte(fmt.Sprintf(`{"id":%q,"title":"Fixture","media":[]}`, id))
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: id, Raw: raw}, Raw: raw})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION test_hold_card_update() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock(18273645); RETURN NEW; END $$;
		CREATE TRIGGER test_hold_card_update BEFORE UPDATE ON provider_source_entity FOR EACH ROW EXECUTE FUNCTION test_hold_card_update()`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var holderPID int
	if err := tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &holderPID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(18273645)`); err != nil {
		t.Fatal(err)
	}
	accepted := make(chan error, 1)
	go func() {
		accepted <- cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: raw, Graph: graph, ReleaseURLRelationsIncluded: true,
		})
	}()
	var acceptancePID int
	for {
		if err := db.NewRaw(`SELECT COALESCE((SELECT pid FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND ? = ANY(pg_blocking_pids(pid)) AND query LIKE '%UPDATE provider_source_entity%' LIMIT 1), 0)`, holderPID).Scan(ctx, &acceptancePID); err != nil {
			t.Fatal(err)
		}
		if acceptancePID != 0 {
			break
		}
		select {
		case err := <-accepted:
			t.Fatalf("acceptance did not block with source lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	go func() { done <- deliver(admission.Operation) }()
	for {
		var blocked bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND ? = ANY(pg_blocking_pids(pid)))`, acceptancePID).Scan(ctx, &blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("delivery did not wait for source lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	finished, err = repo.GetOperation(ctx, second.ID)
	if err != nil || finished.State != "succeeded" || finished.Stage != "provider_cache_fresh" {
		t.Fatalf("source-lock operation=%+v err=%v", finished, err)
	}
	if err := db.NewRaw(`SELECT generation FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, *second.ProviderSourceID, *second.ProviderCacheKey).Scan(ctx, &after); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 || after != generation {
		t.Fatalf("source-lock fresh refresh: requests=%d generation=%d->%d", requests.Load(), generation, after)
	}
}
