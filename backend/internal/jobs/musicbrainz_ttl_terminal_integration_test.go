//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
)

type ttlDiscardWorker struct {
	river.WorkerDefaults[service.ProviderFetchOperationArgs]
}

func (*ttlDiscardWorker) Work(context.Context, *river.Job[service.ProviderFetchOperationArgs]) error {
	return errors.New("injected terminal failure")
}

func TestMusicBrainzTTLTerminalRecoveryFreesBudgetPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo := persistence.NewSetupManagerRepository(db)
	operations := service.NewOperations(repo)
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "terminal", Endpoint: "https://example.invalid", ConfigurationIdentity: "terminal"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,'release',?,0,0,1,?)`, source.ID, provider.ID, uuid.NewString(), now.Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &ttlDiscardWorker{})
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := InstallRiverTerminalTrigger(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, 1)
	startListener := func() (context.CancelFunc, <-chan struct{}) {
		listenCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			RunRiverTerminalListener(listenCtx, config, func(ctx context.Context, id int64) error {
				return RecoverTerminalMusicBrainzTTL(ctx, repo, operations, &id)
			}, func(ctx context.Context) error {
				err := RecoverTerminalMusicBrainzTTL(ctx, repo, operations, nil)
				select {
				case ready <- struct{}{}:
				default:
				}
				return err
			}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()
		return stop, done
	}
	stopListener, done := startListener()
	defer func() { stopListener(); <-done }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	list := func() []persistence.MusicBrainzTTLCandidate {
		t.Helper()
		result, err := repo.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, 24*time.Hour, time.Now().UTC(), 2)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	admit := func(id string) *persistence.Operation {
		t.Helper()
		key := "release-lookup:" + id
		intent, _ := json.Marshal(map[string]any{"schema_version": 1, "mbid": id, "ttl_refresh": true})
		op := &persistence.Operation{ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot: intent, ProviderSourceID: &source.ID, ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key}
		result, err := repo.AdmitMusicBrainzTTL(ctx, op, client, service.ProviderFetchOperationArgs{OperationID: op.ID}, 24*time.Hour, time.Now().UTC(), 4)
		if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
			t.Fatalf("admit: %+v %v", result, err)
		}
		return op
	}
	first := list()
	if len(first) != 2 {
		t.Fatalf("initial candidates: %+v", first)
	}
	op := admit(first[0].MBID)
	second := admit(first[1].MBID)
	cancelWake, unsubscribeCancel := operations.Subscribe(op.ID)
	defer unsubscribeCancel()
	discardWake, unsubscribeDiscard := operations.Subscribe(second.ID)
	defer unsubscribeDiscard()
	awaitFailedWake := func(id uuid.UUID, wake <-chan struct{}) {
		t.Helper()
		select {
		case <-wake:
		case <-ctx.Done():
			t.Fatalf("waiting for operation wake: %v", ctx.Err())
		}
		current, err := repo.GetOperation(ctx, id)
		if err != nil || current.State != "failed" {
			t.Fatalf("operation after wake: %+v, %v", current, err)
		}
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("budget not full: %+v", got)
	}
	if _, err := client.JobCancel(ctx, *op.RiverJobID); err != nil {
		t.Fatal(err)
	}
	awaitFailedWake(op.ID, cancelWake)
	if err := RecoverTerminalMusicBrainzTTL(ctx, repo, operations, op.RiverJobID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelWake:
		t.Fatal("no-op recovery sent a duplicate wake")
	default:
	}
	next := list()
	if len(next) != 1 || next[0].MBID == first[0].MBID {
		t.Fatalf("freed slot or cooldown: %+v", next)
	}
	refill := admit(next[0].MBID)
	catchUpWake, unsubscribeCatchUp := operations.Subscribe(refill.ID)
	defer unsubscribeCatchUp()
	// Let River itself exhaust this delivery, keeping the replacement queued.
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='scheduled', scheduled_at=now()+interval '1 hour' WHERE id=?`, *refill.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET max_attempts=1 WHERE id=?`, *second.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := client.Stop(stopCtx); err != nil {
			t.Error(err)
		}
	}()
	awaitFailedWake(second.ID, discardWake)
	var state string
	if err := db.NewRaw(`SELECT state FROM river_job WHERE id=?`, *second.RiverJobID).Scan(ctx, &state); err != nil || state != "discarded" {
		t.Fatalf("River discard: state=%s err=%v", state, err)
	}
	stopCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	if err := client.Stop(stopCtx); err != nil {
		stop()
		t.Fatal(err)
	}
	stop()
	next = list()
	if len(next) != 1 || next[0].MBID == first[1].MBID {
		t.Fatalf("discard did not free a slot with cooldown: %+v", next)
	}
	admit(next[0].MBID)

	// Lose a terminal notification and its River row before reconnect. The
	// exact-ID path must not infer failure from absence; catch-up may do so.
	stopListener()
	<-done
	if _, err := client.JobCancel(ctx, *refill.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *refill.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := RecoverTerminalMusicBrainzTTL(ctx, repo, operations, refill.RiverJobID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-catchUpWake:
		t.Fatal("exact recovery of a missing job sent a wake")
	default:
	}
	current, err := repo.GetOperation(ctx, refill.ID)
	if err != nil || current.State != "queued" {
		t.Fatalf("exact recovery of missing job: %+v, %v", current, err)
	}
	stopListener, done = startListener()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	awaitFailedWake(refill.ID, catchUpWake)
	current, err = repo.GetOperation(ctx, refill.ID)
	if err != nil || current.State != "failed" {
		t.Fatalf("reconnect recovery of pruned job: %+v, %v", current, err)
	}
	next = list()
	if len(next) != 1 || "release-lookup:"+next[0].MBID == *refill.ProviderCacheKey {
		t.Fatalf("pruned delivery did not free a slot with cooldown: %+v", next)
	}
	admit(next[0].MBID)
}
