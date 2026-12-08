//go:build integration

package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestProviderFetchTTLCooldownSurvivesDismissPostgreSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	db := testpostgres.OpenMigratedWithRiver(t)
	const mbid = "11111111-1111-4111-8111-111111111111"
	var requests atomic.Int32
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/ws/2/release/"+mbid || r.URL.Query().Has("query") {
			t.Errorf("unexpected provider request: %s %s", r.Method, r.URL)
		}
		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"title":"Fixture","media":[]}`, mbid)
	}))
	defer server.Close()

	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewProviderFetchWorker(fetch, nil))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fetch.WithDurableOperations(repo, client)
	operations := service.NewOperationsWithRiver(repo, client)
	worker := NewProviderFetchWorker(fetch, operations)
	deliver := func(op *persistence.Operation) *persistence.Operation {
		t.Helper()
		if op == nil || op.RiverJobID == nil {
			t.Fatal("delivery has no River job")
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID); err != nil {
			t.Fatal(err)
		}
		workErr := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: &rivertype.JobRow{ID: *op.RiverJobID},
			Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
		})
		got, err := repo.GetOperation(ctx, op.ID)
		if err != nil || (workErr != nil && (got == nil || got.State != "failed")) {
			t.Fatalf("delivery: operation=%+v read=%v work=%v", got, err, workErr)
		}
		return got
	}
	initial, err := fetch.StartProviderOperation(ctx, "release_lookup", mbid, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := deliver(initial); got.State != "succeeded" || requests.Load() != 1 {
		t.Fatalf("initial delivery=%+v requests=%d", got, requests.Load())
	}
	localID, artistID := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Fixture')`, localID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Artist','')`, localID, artistID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method)
		SELECT provider_id,id,?,'manual' FROM provider_release WHERE provider_key=? AND provider_id=?`, localID, mbid, *initial.ProviderID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=?
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		time.Now().Add(-time.Duration(settings.DefaultMusicBrainzMetadataTTLHours+1)*time.Hour), *initial.ProviderSourceID, mbid); err != nil {
		t.Fatal(err)
	}
	type card struct {
		Checked  time.Time `bun:"last_successful_check_at"`
		Revision int64     `bun:"content_revision"`
		Fields   string    `bun:"fields"`
	}
	readCard := func() card {
		t.Helper()
		var c card
		if err := db.NewRaw(`SELECT last_successful_check_at,content_revision,fields::text AS fields FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, *initial.ProviderSourceID, mbid).Scan(ctx, &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	beforeCard := readCard()
	due, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid)
	if err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	failed := deliver(due)
	if failed.State != "failed" || failed.SafeError == nil || requests.Load() < 2 {
		t.Fatalf("failed delivery=%+v requests=%d", failed, requests.Load())
	}
	if after := readCard(); after != beforeCard {
		t.Fatalf("failure changed accepted card: before=%+v after=%+v", beforeCard, after)
	}
	var until time.Time
	cooldownArgs := []any{*failed.ProviderSourceID, *failed.ProviderConfigurationIdentity, failed.Kind, *failed.ProviderCacheKey}
	if err := db.NewRaw(`SELECT cooldown_until FROM provider_musicbrainz_ttl_cooldown
		WHERE provider_source_id=? AND configuration_identity=? AND operation_kind=? AND provider_cache_key=?`, cooldownArgs...).Scan(ctx, &until); err != nil || !until.After(time.Now()) {
		t.Fatalf("expected durable future cooldown: until=%v err=%v", until, err)
	}
	counts := func() (int, int) {
		t.Helper()
		var ops, jobs int
		if err := db.NewRaw(`SELECT (SELECT count(*) FROM operation), (SELECT count(*) FROM river_job)`).Scan(ctx, &ops, &jobs); err != nil {
			t.Fatal(err)
		}
		return ops, jobs
	}
	beforeOps, beforeJobs := counts()
	beforeRequests := requests.Load()
	if retried, err := operations.Retry(ctx, failed.ID); err == nil || retried != nil {
		t.Fatalf("retry during cooldown=%+v err=%v", retried, err)
	}
	afterFailure, err := repo.GetOperation(ctx, failed.ID)
	if err != nil || !reflect.DeepEqual(failed, afterFailure) {
		t.Fatalf("retry changed failed operation: before=%+v after=%+v err=%v", failed, afterFailure, err)
	}
	if ops, jobs := counts(); ops != beforeOps || jobs != beforeJobs || requests.Load() != beforeRequests {
		t.Fatalf("retry produced work: ops %d->%d jobs %d->%d HTTP %d->%d", beforeOps, ops, beforeJobs, jobs, beforeRequests, requests.Load())
	}
	if err := operations.Dismiss(ctx, failed.ID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id=?`, failed.ID).Scan(ctx, &remaining); err != nil || remaining != 0 {
		t.Fatalf("dismissed operation remains: count=%d err=%v", remaining, err)
	}
	if op, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid); op != nil || !errors.Is(err, service.ErrMusicBrainzMetadataCooling) {
		t.Fatalf("manual admission during cooldown=%+v err=%v", op, err)
	}
	sweep := service.NewMusicBrainzTTLSweep(fetch, repo, client)
	if err := sweep.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if ops, jobs := counts(); ops != beforeOps-1 || jobs != beforeJobs || requests.Load() != beforeRequests {
		t.Fatalf("dismissed cooldown admitted work: ops=%d jobs=%d HTTP=%d", ops, jobs, requests.Load())
	}
	if after := readCard(); after != beforeCard {
		t.Fatalf("cooldown changed accepted card: before=%+v after=%+v", beforeCard, after)
	}
	result, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_ttl_cooldown SET cooldown_until=now()-interval '1 second'
		WHERE provider_source_id=? AND configuration_identity=? AND operation_kind=? AND provider_cache_key=?`, cooldownArgs...)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("expire cooldown: affected=%d err=%v", n, err)
	}
	fail.Store(false)
	resumed, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid)
	if err != nil || resumed == nil {
		t.Fatalf("admission after expiry=%+v err=%v", resumed, err)
	}
	if got := deliver(resumed); got.State != "succeeded" || requests.Load() != beforeRequests+1 {
		t.Fatalf("delivery after expiry=%+v requests=%d", got, requests.Load())
	}
	if after := readCard(); !after.Checked.After(beforeCard.Checked) {
		t.Fatalf("successful refresh did not advance accepted card: before=%+v after=%+v", beforeCard, after)
	}
}
