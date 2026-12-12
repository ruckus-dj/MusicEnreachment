//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type blockingCatalogExecutor struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
	target  string
	done    chan struct{}
}

func (executor *blockingCatalogExecutor) ExecuteCatalogEntity(ctx context.Context, args persistence.MusicBrainzCatalogEntityArgs) error {
	executor.once.Do(func() {
		close(executor.started)
		select {
		case <-executor.release:
		case <-ctx.Done():
		}
	})
	if args.MBID == executor.target {
		close(executor.done)
	}
	return ctx.Err()
}

func TestMusicBrainzEnrichmentTerminalUncapsRiverPostgreSQL(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("reconnect=%t", reconnect), func(t *testing.T) {
			// Fixture cloning has its own deadline and must not consume the delivery budget.
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			registry := settings.New(persistence.NewSettingsRepository(db), nil)
			if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://musicbrainz.example"); err != nil {
				t.Fatal(err)
			}
			cache := persistence.NewProviderCacheRepository(db)
			fetch := service.NewProviderFetchService(registry, nil, cache)
			current, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
			if err != nil {
				t.Fatal(err)
			}
			source, err := cache.ResolveMusicBrainzSource(ctx, current.Endpoint, current.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			const release = "10000000-0000-4000-8000-000000000001"
			const recording = "10000000-0000-4000-8000-000000000002"
			payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Release","media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"20000000-0000-4000-8000-000000000001","position":1,"number":"1","title":"Track","recording":{"id":%q,"title":"Summary"}}]}]}`, release, recording))
			graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: release, Raw: payload}})
			if err != nil {
				t.Fatal(err)
			}
			ticket, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+release, source.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Revision: release, Payload: payload, Graph: graph}); err != nil {
				t.Fatal(err)
			}
			executor := &blockingCatalogExecutor{started: make(chan struct{}), release: make(chan struct{}), target: recording, done: make(chan struct{})}
			client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, NewProviderCatalogEntityWorker(executor))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			if err := InstallRiverTerminalTrigger(ctx, db.DB); err != nil {
				t.Fatal(err)
			}
			// A one-job budget exercises exactly the same active-cap path as
			// production without waiting for 64 serialized River deliveries.
			args := persistence.MusicBrainzCatalogEntityArgs{
				SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity,
				EntityKind: "recording", MBID: "30000000-0000-4000-8000-000000000001",
			}
			if _, err := client.Insert(ctx, args, nil); err != nil {
				t.Fatal(err)
			}
			handoff := NewMusicBrainzEnrichmentHandoff()
			initial := make(chan struct{}, 1)
			logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
			handoffDone := make(chan struct{})
			go func() {
				defer close(handoffDone)
				handoff.Run(ctx, pool.Config().ConnConfig, func(ctx context.Context) error {
					_, err := cache.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1)
					select {
					case initial <- struct{}{}:
					default:
					}
					return err
				}, logger)
			}()
			terminalReady := make(chan struct{}, 2)
			terminalDone := make(chan struct{})
			go func() {
				defer close(terminalDone)
				fail := reconnect
				RunRiverTerminalListener(ctx, pool.Config().ConnConfig, func(_ context.Context, _ int64) error {
					if fail {
						fail = false
						return errors.New("force terminal reconnect")
					}
					handoff.Wake()
					return nil
				}, func(context.Context) error {
					handoff.Wake()
					terminalReady <- struct{}{}
					return nil
				}, logger)
			}()
			defer func() { cancel(); <-terminalDone; <-handoffDone }()
			select {
			case <-initial:
			case <-ctx.Done():
				t.Fatal("initial capped dispatch did not finish")
			}
			select {
			case <-terminalReady:
			case <-ctx.Done():
				t.Fatal("terminal listener did not subscribe")
			}
			var pendingJobCount int
			if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind='musicbrainz_catalog_entity_v1' AND args->>'mbid'=?`, recording).Scan(ctx, &pendingJobCount); err != nil {
				t.Fatal(err)
			}
			if pendingJobCount != 0 {
				t.Fatalf("recording was enqueued despite the full active cap: %d", pendingJobCount)
			}
			if err := client.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer func() {
				// Stop waits for running jobs, including a delivery that starts just after a test failure.
				select {
				case <-executor.release:
				default:
					close(executor.release)
				}
				stopRiverClient(t, client)
			}()
			select {
			case <-executor.started:
			case <-ctx.Done():
				t.Fatalf("capped delivery did not start: %v", ctx.Err())
			}
			close(executor.release)
			if reconnect {
				select {
				case <-terminalReady:
				case <-ctx.Done():
					t.Fatal("terminal listener did not reconnect")
				}
			}
			select {
			case <-executor.done:
			case <-ctx.Done():
				var states string
				_ = db.NewRaw(`SELECT COALESCE(string_agg(state::text || ':' || count, ','),'') FROM
					(SELECT state,count(*)::text AS count FROM river_job GROUP BY state) s`).Scan(context.Background(), &states)
				t.Fatalf("pending recording was not delivered after the cap cleared; states=%s", states)
			}
		})
	}
}

func TestMusicBrainzEnrichmentRenewedByUnchangedReleasePostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://musicbrainz.example"); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	fetch := service.NewProviderFetchService(registry, nil, cache)
	current, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := cache.ResolveMusicBrainzSource(ctx, current.Endpoint, current.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewProviderCatalogEntityWorker(nil))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	const release = "10000000-0000-4000-8000-000000000001"
	const recording = "10000000-0000-4000-8000-000000000002"
	payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Release","media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"20000000-0000-4000-8000-000000000001","position":1,"number":"1","title":"Track","recording":{"id":%q,"title":"Summary"}}]}]}`, release, recording))
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: release, Raw: payload}})
	if err != nil {
		t.Fatal(err)
	}
	accept := func() persistence.ProviderSuccessfulResponse {
		t.Helper()
		ticket, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+release, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		response := persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: payload, Graph: graph}
		if err := cache.ApplySuccessfulResponse(ctx, response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	dispatch := func(want int) {
		t.Helper()
		if count, err := cache.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2); err != nil || count != want {
			t.Fatalf("dispatch = %d, %v; want %d", count, err, want)
		}
	}
	initial := accept()
	dispatch(1)
	var oldID int64
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=max_attempts,attempted_at=now()
		WHERE kind=? AND args->>'mbid'=? RETURNING id`, (persistence.MusicBrainzCatalogEntityArgs{}).Kind(), recording).Scan(ctx, &oldID); err != nil {
		t.Fatal(err)
	}
	renewed := accept()
	dispatch(0) // The final attempt was already running when renewed.
	discard := func(id int64) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
	}
	discard(oldID)
	dispatch(1)
	var nextID, revision int64
	if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args->>'mbid'=? AND state='available'`,
		(persistence.MusicBrainzCatalogEntityArgs{}).Kind(), recording).Scan(ctx, &nextID); err != nil || nextID == oldID {
		t.Fatalf("replacement job = %d (old %d), %v", nextID, oldID, err)
	}
	if err := db.NewRaw(`SELECT content_revision FROM provider_musicbrainz_enrichment WHERE predecessor_kind='release' AND predecessor_mbid=?`, release).Scan(ctx, &revision); err != nil || revision != 1 {
		t.Fatalf("unchanged release revision = %d, %v", revision, err)
	}
	discard(nextID)
	dispatch(0)
	if err := cache.ApplySuccessfulResponse(ctx, renewed); err != nil {
		t.Fatal(err)
	}
	dispatch(0) // Replaying the same accepted generation isn't a new request.
	if err := cache.ApplySuccessfulResponse(ctx, initial); err == nil {
		t.Fatal("older generation was accepted")
	}
}
