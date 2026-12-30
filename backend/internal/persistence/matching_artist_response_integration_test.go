//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

type rejectDiscographyHTTP struct{ calls atomic.Int64 }

func (transport *rejectDiscographyHTTP) RoundTrip(*http.Request) (*http.Response, error) {
	transport.calls.Add(1)
	return nil, fmt.Errorf("unexpected provider HTTP request")
}

func TestMandatoryArtistSearchReplayPrecedesRetryAndExhaustionPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	ctx := run.ctx
	if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, run.fence); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
	if err := run.cache.ApplySuccessfulDiscovery(ctx, acceptedMandatorySearchFixture(run, payload)); err != nil {
		t.Fatal(err)
	}
	if replayed, err := run.cache.ReplayMatchingArtistResponse(ctx, run.fence); replayed || err != nil {
		t.Fatalf("mandatory receipt fell through to legacy replay: replayed=%v, err=%v", replayed, err)
	}
	// Replay must still work from the dependency without a delivery receipt.
	run.exec(t, `UPDATE operation SET provider_result_revision=0,provider_result_epoch=NULL,
		provider_result_order=NULL,provider_result_generation=NULL,provider_result_digest=NULL,
		provider_result_kind=NULL WHERE id=?`, run.operation.ID)
	if _, err := migrations.RollbackLastGroup(ctx, run.db); err == nil ||
		!strings.Contains(err.Error(), "cannot roll back application baseline") {
		t.Fatalf("rollback refused pending receipt incorrectly: %v", err)
	}
	run.exec(t, `UPDATE operation SET mandatory_artist_search_attempts=3,
		mandatory_artist_search_retry_at=clock_timestamp()+interval '1 hour',
		provider_delivery_claimed_at=clock_timestamp()-interval '6 minutes' WHERE id=?`, run.operation.ID)
	registry := settings.New(persistence.NewSettingsRepository(run.db), nil)
	transport := &rejectDiscographyHTTP{}
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil)
	fetch := service.NewProviderFetchService(registry, factory, run.cache).WithDurableOperations(run.repository, run.client)
	worker := jobs.NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(run.repository, run.client))
	client, ok := run.client.(*river.Client[*sql.Tx])
	if !ok {
		t.Fatal("expected the admission River client")
	}
	deliver := func(attempt int) error {
		t.Helper()
		run.exec(t, `UPDATE river_job SET attempt=?,attempted_at=GREATEST(clock_timestamp(),attempted_at+interval '1 microsecond')
			WHERE id=? AND state='running' AND attempt=?`, attempt, run.fence.RiverJobID, attempt-1)
		row, err := client.JobGet(ctx, run.fence.RiverJobID)
		if err != nil || row == nil || row.Attempt != attempt || row.AttemptedAt == nil || row.Queue != persistence.MusicBrainzFetchQueue {
			t.Fatalf("read search execution %d: %v", attempt, err)
		}
		delivery, err := jobs.WithMusicBrainzDelivery(ctx, run.db, client, row)
		if err != nil || !musicbrainz.HasDelivery(delivery) {
			t.Fatalf("admit search execution %d: %v", attempt, err)
		}
		return worker.Work(delivery, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: row, Args: service.ProviderFetchOperationArgs{OperationID: run.operation.ID},
		})
	}
	checkWakes := func(want int) {
		t.Helper()
		var deliveries, queued, linked int
		err := run.db.NewRaw(`SELECT (SELECT count(*) FROM matching_delivery WHERE run_id=?),
			count(*),count(d.river_job_id) FROM river_job j
			LEFT JOIN matching_delivery d ON d.river_job_id=j.id AND d.run_id=?
			WHERE j.kind=? AND j.args->>'operation_id'=?`, run.admission.OriginalRunID, run.admission.OriginalRunID,
			(persistence.MatchingEvaluationWakeArgs{}).Kind(), run.admission.OriginalRunID.String()).Scan(ctx, &deliveries, &queued, &linked)
		if err != nil || deliveries != want || queued != want || linked != want || transport.calls.Load() != 0 {
			t.Fatalf("deliveries=%d jobs=%d linked=%d want=%d HTTP=%d err=%v", deliveries, queued, linked, want, transport.calls.Load(), err)
		}
	}

	// Force the final wake registration to fail. Neither success write can
	// survive the aborted transaction, and the already accepted payload must.
	run.exec(t, `CREATE FUNCTION refuse_matching_wake() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'injected wake registration failure'; END; $$;
		CREATE TRIGGER refuse_matching_wake BEFORE INSERT ON matching_delivery
		FOR EACH ROW EXECUTE FUNCTION refuse_matching_wake()`)
	var failure *pgconn.PgError
	if err := deliver(2); !errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) ||
		!errors.As(err, &failure) || failure.Code != "P0001" || failure.Message != "injected wake registration failure" {
		t.Fatalf("expected the injected wake failure through the delivery journal: %v", err)
	}
	checkWakes(1) // Only the original admission, no orphan River job.
	var pending bool
	if err := run.db.NewRaw(`SELECT child.state='running' AND dependency.terminal_outcome IS NULL
			AND dependency.settled_at IS NULL AND dependency.accepted_artist_response->'payload'=?::jsonb
			AND child.mandatory_artist_search_attempts=3 AND child.mandatory_artist_search_retry_at>clock_timestamp()
		FROM operation child JOIN matching_provider_dependency dependency ON dependency.request_id=child.id
		WHERE child.id=?`, string(payload), run.operation.ID).Scan(ctx, &pending); err != nil || !pending {
		t.Fatalf("aborted wake left partial settlement: pending=%v, err=%v", pending, err)
	}
	run.exec(t, `DROP TRIGGER refuse_matching_wake ON matching_delivery`)
	run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=clock_timestamp()-interval '6 minutes' WHERE id=?`, run.operation.ID)
	for _, attempt := range []int{3, 4} {
		if err := deliver(attempt); err != nil {
			t.Fatalf("redeliver captured search: %v", err)
		}
		checkWakes(2) // Admission and exactly one wake, including after redelivery.
	}
	settled, err := run.repository.GetOperation(ctx, run.operation.ID)
	if err != nil || settled.State != "succeeded" || settled.Stage != "provider_result_reused" || transport.calls.Load() != 0 {
		t.Fatalf("redelivered operation=%+v HTTP=%d err=%v", settled, transport.calls.Load(), err)
	}
	receipt, err := run.repository.GetMatchingArtistResponse(ctx, run.admission.OriginalRunID, run.operation.ID)
	if err != nil || receipt == nil || !sameJSON(receipt.Payload, payload) {
		t.Fatalf("empty page receipt=%+v err=%v", receipt, err)
	}
	var complete bool
	if err := run.db.NewRaw(`SELECT child.mandatory_artist_search_attempts=3 AND dependency.terminal_outcome='succeeded'
			AND dependency.settled_at IS NOT NULL FROM operation child
		JOIN matching_provider_dependency dependency ON dependency.request_id=child.id WHERE child.id=?`,
		run.operation.ID).Scan(ctx, &complete); err != nil || !complete {
		t.Fatalf("settled dependency with unchanged exhausted budget=%v err=%v", complete, err)
	}
}

func TestMandatoryArtistSearchRejectsForeignAndOlderReceiptsPostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	for _, name := range []string{"foreign operation", "older attempt", "unattributed legacy"} {
		t.Run(name, func(t *testing.T) {
			run := next(t)
			ctx := run.ctx
			payload := json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
			receiptID := run.operation.ID
			if name == "foreign operation" {
				receiptID = uuid.New()
			}
			if name == "older attempt" {
				run.exec(t, `UPDATE operation SET attempt=2 WHERE id=?`, run.operation.ID)
				run.fence.Attempt = 2
			}
			receipt := map[string]any{"kind": run.operation.Kind, "cache_key": run.operation.ProviderCacheKey, "payload": payload}
			if name != "unattributed legacy" {
				receipt["search_delivery"] = map[string]any{"operation_id": receiptID, "attempt": 1}
			}
			raw, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			run.exec(t, `UPDATE matching_provider_dependency SET accepted_artist_response=?::jsonb WHERE request_id=?`,
				string(raw), run.operation.ID)
			settled, err := run.cache.SettleAcceptedMandatoryArtistSearch(ctx, run.fence, run.client, "provider_result_reused")
			if err != nil || settled {
				t.Fatalf("non-owning receipt settled=%v err=%v", settled, err)
			}
			if attempts, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, run.fence); err != nil || attempts != 1 {
				t.Fatalf("reserve actual dispatch: attempts=%d err=%v", attempts, err)
			}
			if err := run.cache.ApplySuccessfulDiscovery(ctx, acceptedMandatorySearchFixture(run, payload)); err != nil {
				t.Fatalf("capture actual response: %v", err)
			}
			if settled, err := run.cache.SettleAcceptedMandatoryArtistSearch(ctx, run.fence, run.client, "provider_response_saved"); err != nil || !settled {
				t.Fatalf("actual response settled=%v err=%v", settled, err)
			}
		})
	}
}

func TestMandatoryArtistSearchReplayRequiresCurrentTargetPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	ctx := run.ctx
	if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, run.fence); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
	if err := run.cache.ApplySuccessfulDiscovery(ctx, acceptedMandatorySearchFixture(run, payload)); err != nil {
		t.Fatal(err)
	}
	run.exec(t, `UPDATE incoming_matching_generation SET high_water=high_water+1 WHERE current_run_id=?`, run.admission.OriginalRunID)
	settled, err := run.cache.SettleAcceptedMandatoryArtistSearch(ctx, run.fence, run.client, "provider_result_reused")
	if settled || !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
		t.Fatalf("replayed against a superseding target generation: settled=%v, err=%v", settled, err)
	}
	var pending bool
	if err := run.db.NewRaw(`SELECT terminal_outcome IS NULL FROM matching_provider_dependency WHERE request_id=?`,
		run.operation.ID).Scan(ctx, &pending); err != nil || !pending {
		t.Fatalf("stale replay changed dependency: pending=%v, err=%v", pending, err)
	}
}

func acceptedMandatorySearchFixture(run pendingAutomaticArtistDelivery, payload json.RawMessage) persistence.ProviderSuccessfulResponse {
	return persistence.ProviderSuccessfulResponse{
		Ticket: persistence.ProviderRefreshTicket{
			ProviderSourceID: *run.operation.ProviderSourceID, ProviderID: *run.operation.ProviderID,
			CacheKey: *run.operation.ProviderCacheKey, ConfigurationIdentity: *run.operation.ProviderConfigurationIdentity,
		},
		FetchedAt: time.Now().UTC(), Payload: payload, Delivery: &run.fence,
	}
}

func TestMandatoryDiscoveryConcurrentChildReplacementPostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			run := next(t)
			if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(run.ctx, run.fence); err != nil {
				t.Fatal(err)
			}
			response := acceptedMandatorySearchFixture(run, json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`))
			hook := &mandatoryBudgetWriteHook{db: run.db, fence: run.fence, rollback: rollback, match: "UPDATE OPERATION SET PROVIDER_RESULT_REVISION"}
			err := persistence.NewProviderCacheRepository(run.db.WithQueryHook(hook)).ApplySuccessfulDiscovery(run.ctx, response)
			if hook.hits != 1 || hook.err != nil || (err == nil) != rollback {
				t.Fatalf("hits=%d writer=%v capture=%v", hook.hits, hook.err, err)
			}
			var result, receipt bool
			if err := run.db.NewRaw(`SELECT o.provider_result_revision>0,d.accepted_artist_response IS NOT NULL
				FROM operation o JOIN matching_provider_dependency d ON o.id=d.request_id
				WHERE o.id=? AND d.parent_run_id=?`, run.operation.ID, run.admission.OriginalRunID).Scan(run.ctx, &result, &receipt); err != nil || result != rollback || receipt != rollback {
				t.Fatalf("result=%t receipt=%t err=%v", result, receipt, err)
			}
		})
	}
}

func TestMandatoryDiscoveryConcurrentReceiptWinnerPostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	// Only the rollback winner publishes a graph. Run it last.
	for _, scenario := range []string{"terminal commit", "incompatible receipt", "compatible receipt", "terminal rollback"} {
		t.Run(scenario, func(t *testing.T) {
			run := next(t)
			ctx, db := run.ctx, run.db
			if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, run.fence); err != nil {
				t.Fatal(err)
			}
			payload := json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
			winnerPayload := payload
			if scenario == "incompatible receipt" {
				winnerPayload = json.RawMessage(`{"count":1,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
			}
			raw, err := json.Marshal(map[string]any{
				"kind": run.operation.Kind, "cache_key": run.operation.ProviderCacheKey, "payload": winnerPayload,
				"search_delivery": map[string]any{"operation_id": run.operation.ID, "attempt": run.fence.Attempt},
			})
			if err != nil {
				t.Fatal(err)
			}
			key := uuid.NewString()
			response := acceptedMandatorySearchFixture(run, payload)
			response.Graph = persistence.ProviderGraph{
				Artists: []persistence.ProviderArtist{{ID: uuid.New(), ProviderKey: key}},
				Entities: []persistence.ProviderSourceEntity{{Kind: "artist", ProviderKey: key, Name: "Discovery",
					Authority: 1, Fields: json.RawMessage(`{"name":"Discovery"}`)}},
			}
			var operationVersion string
			if err := db.NewRaw(`SELECT ctid::text FROM operation WHERE id=?`, run.operation.ID).Scan(ctx, &operationVersion); err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			var blocker int
			if err := tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &blocker); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(scenario, "terminal") {
				_, err = tx.NewRaw(`UPDATE matching_provider_dependency SET terminal_outcome='failed',settled_at=now() WHERE request_id=?`, run.operation.ID).Exec(ctx)
			} else {
				_, err = tx.NewRaw(`UPDATE matching_provider_dependency SET accepted_artist_response=?::jsonb WHERE request_id=?`, string(raw), run.operation.ID).Exec(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			var winnerCTID string
			if err := tx.NewRaw(`SELECT ctid::text FROM matching_provider_dependency WHERE request_id=?`, run.operation.ID).Scan(ctx, &winnerCTID); err != nil {
				t.Fatal(err)
			}
			raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				defer close(done)
				done <- run.cache.ApplySuccessfulDiscovery(raceCtx, response)
			}()
			// Deferred cancellation and rollback release a blocked writer even
			// on Fatal. Wait before the next case restores the shared rows.
			t.Cleanup(func() { <-done })
			deadline := time.Now().Add(5 * time.Second)
			for {
				var blocked bool
				if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))
					AND query LIKE '%UPDATE matching_provider_dependency SET accepted_artist_response%')`, blocker).Scan(ctx, &blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("discovery returned before dependency update: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					var query string
					_ = db.NewRaw(`SELECT COALESCE((SELECT query FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)) LIMIT 1),'')`, blocker).Scan(ctx, &query)
					t.Fatalf("discovery did not wait at dependency update; blocked query: %s", query)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if scenario == "terminal rollback" {
				err = tx.Rollback()
			} else {
				err = tx.Commit()
			}
			if err != nil {
				t.Fatal(err)
			}
			err = <-done
			stale := scenario == "terminal commit" || scenario == "incompatible receipt"
			if (err != nil) != stale {
				t.Errorf("discovery error=%v, want stale=%t", err, stale)
			}
			var graphExists, operationChanged bool
			if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?),
				(SELECT ctid::text<>? FROM operation WHERE id=?)`,
				*run.operation.ProviderSourceID, key, operationVersion, run.operation.ID).Scan(ctx, &graphExists, &operationChanged); err != nil {
				t.Fatal(err)
			}
			wantWrite := scenario == "terminal rollback"
			if graphExists != wantWrite || operationChanged != wantWrite {
				t.Errorf("wantWrite=%t graphExists=%t operationChanged=%t", wantWrite, graphExists, operationChanged)
			}
			var state struct {
				Terminal *string `bun:"terminal_outcome"`
				Receipt  []byte  `bun:"accepted_artist_response"`
				CTID     string  `bun:"tuple_id"`
			}
			if err := db.NewRaw(`SELECT terminal_outcome,accepted_artist_response,ctid::text AS tuple_id
				FROM matching_provider_dependency WHERE request_id=?`, run.operation.ID).Scan(ctx, &state); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "terminal commit":
				if state.Terminal == nil || *state.Terminal != "failed" || len(state.Receipt) != 0 || state.CTID != winnerCTID {
					t.Errorf("terminal winner overwritten: %+v", state)
				}
			case "terminal rollback":
				if state.Terminal != nil || len(state.Receipt) == 0 {
					t.Errorf("rollback prevented capture: %+v", state)
				}
			default:
				if state.Terminal != nil || !sameJSON(state.Receipt, raw) || state.CTID != winnerCTID {
					t.Errorf("receipt winner rewritten: %+v", state)
				}
			}
		})
	}
}

func TestMatchingArtistSiblingReceiptDoesNotBumpMandatoryRevisionPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	ctx, db := run.ctx, run.db
	runID := run.admission.OriginalRunID
	if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, run.fence); err != nil {
		t.Fatal(err)
	}

	artist := uuid.NewString()
	key := "artist-lookup:" + artist
	lookup := &persistence.Operation{
		ID: uuid.New(), Kind: "provider_artist_lookup", State: "queued", Stage: "queued", Attempt: 1,
		InputSnapshot:    json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q}`, artist)),
		ProviderSourceID: run.operation.ProviderSourceID, ProviderID: run.operation.ProviderID,
		ProviderConfigurationIdentity: run.operation.ProviderConfigurationIdentity,
		ProviderEndpoint:              run.operation.ProviderEndpoint, ProviderCacheKey: &key,
	}
	if err := run.repository.CreateOperationAndEnqueue(ctx, lookup, run.client,
		service.ProviderFetchOperationArgs{OperationID: lookup.ID}, nil); err != nil {
		t.Fatal(err)
	}
	run.exec(t, `INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, runID, lookup.ID, key)
	run.exec(t, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *lookup.RiverJobID)
	epoch, claimed, err := run.repository.ClaimProviderOperationDelivery(ctx, lookup.ID, 1, *lookup.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim sibling lookup: claimed=%t err=%v", claimed, err)
	}
	run.exec(t, `UPDATE operation SET state='running' WHERE id=?`, lookup.ID)
	ticket, err := run.cache.BeginRefresh(ctx, *lookup.ProviderSourceID, key, *lookup.ProviderConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Sibling artist","sort-name":"Sibling artist"}`, artist))
	graph, err := service.NormalizeMusicBrainzArtistLookup(musicbrainz.LookupResult{
		Entity: musicbrainz.Entity{ID: artist, Raw: payload},
	})
	if err != nil {
		t.Fatal(err)
	}

	readRevision := func(ctx context.Context) int64 {
		t.Helper()
		var revision int64
		if err := db.NewRaw(`SELECT revision FROM artist_search_revision WHERE run_id=?`, runID).Scan(ctx, &revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	before := readRevision(ctx)
	var mandatoryRevision int64
	// Commit the mandatory receipt and then parent progress after the sibling's
	// repeatable-read snapshot starts, before it writes its own receipt.
	hook := &deliveryOptimisticHook{compete: func(ctx context.Context) {
		writer, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		page := json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
		if err := run.cache.ApplySuccessfulDiscovery(writer, acceptedMandatorySearchFixture(run, page)); err != nil {
			t.Fatalf("capture mandatory receipt during sibling transaction: %v", err)
		}
		if _, err := db.ExecContext(writer, `UPDATE matching_run SET provider_wake_generation=provider_wake_generation+1 WHERE id=?`, runID); err != nil {
			t.Fatalf("commit concurrent parent progress: %v", err)
		}
		mandatoryRevision = readRevision(writer)
		if mandatoryRevision <= before {
			t.Fatalf("mandatory capture did not advance revision: before=%d after=%d", before, mandatoryRevision)
		}
	}}
	fence := persistence.ProviderDeliveryFence{
		OperationID: lookup.ID, Attempt: 1, RiverJobID: *lookup.RiverJobID, ExecutionEpoch: epoch,
	}
	repo := persistence.NewProviderCacheRepository(db.WithQueryHook(hook))
	err = repo.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph, Delivery: &fence,
	})
	if err != nil || hook.compete != nil || hook.reads != 1 {
		t.Fatalf("sibling capture must commit without a database retry: attempts=%d err=%v", hook.reads, err)
	}
	if got := readRevision(ctx); got != mandatoryRevision {
		t.Fatalf("sibling capture advanced mandatory revision: got=%d want=%d", got, mandatoryRevision)
	}
	var saved bool
	if err := db.NewRaw(`SELECT COALESCE(accepted_artist_response->'payload'=?::jsonb,false)
		FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=? AND cache_key=?`,
		string(payload), runID, lookup.ID, key).Scan(ctx, &saved); err != nil || !saved {
		t.Fatalf("sibling receipt committed=%t err=%v", saved, err)
	}
}

func TestMatchingDiscographyRedeliveryReplaysCapturedReceiptPostgreSQL(t *testing.T) {
	run := prepareAutomaticArtistDeliveryWithSetup(t, json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`), false,
		func(ctx context.Context, db *bun.DB, fixture *incomingMatchFixture) {
			identity := uuid.NewString()
			if _, err := db.NewRaw(`UPDATE provider_source SET configuration_identity=? WHERE id=?`, identity, fixture.source).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, identity).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		})
	ctx, db := run.ctx, run.db
	var source struct {
		ProviderID uuid.UUID `bun:"provider_id"`
		Identity   string    `bun:"configuration_identity"`
		Endpoint   string    `bun:"endpoint"`
	}
	if err := db.NewRaw(`SELECT provider_id,configuration_identity,endpoint FROM provider_source WHERE id=?`, run.source.source).Scan(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	artist := uuid.NewString()
	key := "artist-discography:" + artist
	input := json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q,"discography":true,"limit":100}`, artist))
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "provider_artist_release_browse", State: "queued", Stage: "queued",
		InputSnapshot: input, Attempt: 1, ProviderSourceID: &run.source.source,
		ProviderID: &source.ProviderID, ProviderConfigurationIdentity: &source.Identity,
		ProviderEndpoint: source.Endpoint, ProviderCacheKey: &key,
	}
	client := openScanEnqueueRiver(t, db)
	args := service.ProviderFetchOperationArgs{OperationID: operation.ID, Discography: true}
	if err := run.repository.CreateOperationAndEnqueue(ctx, operation, client, args, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`,
		run.admission.OriginalRunID, operation.ID, key).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *operation.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	epoch, claimed, err := run.repository.ClaimProviderOperationDelivery(ctx, operation.ID, 1, *operation.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim: %t %v", claimed, err)
	}
	if changed, err := run.repository.TransitionProviderOperationForDelivery(ctx, operation.ID, 1, *operation.RiverJobID, epoch, func(op *persistence.Operation) error {
		op.State, op.Stage = "running", "fetching"
		return nil
	}); err != nil || !changed {
		t.Fatalf("start: %t %v", changed, err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?,?,0,now(),'[]','[]',1,now())`, run.source.source, source.ProviderID, source.Identity, artist).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	snapshotKey := persistence.ArtistDiscographyKey{ProviderSourceID: run.source.source, ConfigurationIdentity: source.Identity, ArtistMBID: artist}
	snapshot, err := run.cache.ReadArtistDiscography(ctx, snapshotKey)
	if err != nil || snapshot == nil {
		t.Fatalf("read catalog: %v", err)
	}
	fence := persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: 1, RiverJobID: *operation.RiverJobID, ExecutionEpoch: epoch}
	if err := run.cache.CaptureMatchingArtistDiscography(ctx, fence, persistence.ArtistDiscographySnapshot{Key: snapshotKey}); err == nil {
		t.Fatal("uncaptured key-only snapshot was accepted")
	}
	if err := run.cache.CaptureMatchingArtistDiscography(ctx, fence, *snapshot); err != nil {
		t.Fatalf("capture original catalog: %v", err)
	}
	wrongKey := snapshotKey
	wrongKey.ArtistMBID = uuid.NewString()
	if err := run.cache.CaptureMatchingArtistDiscography(ctx, fence, persistence.ArtistDiscographySnapshot{Key: wrongKey}); err == nil {
		t.Fatal("replay accepted a different artist")
	}
	staleFence := fence
	staleFence.ExecutionEpoch++
	if err := run.cache.CaptureMatchingArtistDiscography(ctx, staleFence, persistence.ArtistDiscographySnapshot{Key: snapshotKey}); err == nil {
		t.Fatal("replay accepted a stale delivery fence")
	}
	release := uuid.NewString()
	hints, err := json.Marshal([]persistence.ArtistDiscographyReleaseHint{{ReleaseID: release}})
	if err != nil {
		t.Fatal(err)
	}
	keys, err := json.Marshal([]string{release})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE provider_artist_discography SET release_count=1,release_mbids=?::jsonb,release_hints=?::jsonb,content_revision=2
		WHERE provider_source_id=? AND artist_mbid=?`, string(keys), string(hints), run.source.source, artist).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, operation.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	transport := &rejectDiscographyHTTP{}
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil)
	fetch := service.NewProviderFetchService(registry, factory, run.cache).WithDurableOperations(run.repository, client)
	worker := jobs.NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(run.repository, client))
	if err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{JobRow: &rivertype.JobRow{ID: *operation.RiverJobID, Attempt: 1}, Args: args}); err != nil {
		t.Fatalf("redeliver: %v", err)
	}
	settled, err := run.repository.GetOperation(ctx, operation.ID)
	if err != nil || settled.State != "succeeded" || settled.Stage != "provider_result_reused" || transport.calls.Load() != 0 {
		t.Fatalf("redelivery state=%+v HTTP=%d err=%v", settled, transport.calls.Load(), err)
	}
	receipt, err := run.repository.GetMatchingArtistResponse(ctx, run.admission.OriginalRunID, operation.ID)
	if err != nil || receipt == nil {
		t.Fatalf("read settled receipt: %+v %v", receipt, err)
	}
	var saved persistence.ArtistDiscographySnapshot
	if err := json.Unmarshal(receipt.Payload, &saved); err != nil || saved.ContentRevision != 1 || len(saved.ReleaseKeys) != 0 {
		t.Fatalf("receipt changed: %+v %v", saved, err)
	}
}

func TestMatchingDiscographyCaptureConcurrentDependencyWinnerPostgreSQL(t *testing.T) {
	for _, scenario := range []string{"terminal commit", "terminal rollback", "compatible receipt", "incompatible receipt"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			run := prepareAutomaticArtistDeliveryWithSetup(t, json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`), false,
				func(ctx context.Context, db *bun.DB, fixture *incomingMatchFixture) {
					identity := uuid.NewString()
					if _, err := db.NewRaw(`UPDATE provider_source SET configuration_identity=? WHERE id=?`, identity, fixture.source).Exec(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := db.NewRaw(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, identity).Exec(ctx); err != nil {
						t.Fatal(err)
					}
				})
			ctx, db := run.ctx, run.db
			var source struct {
				ProviderID uuid.UUID `bun:"provider_id"`
				Identity   string    `bun:"configuration_identity"`
				Endpoint   string    `bun:"endpoint"`
			}
			if err := db.NewRaw(`SELECT provider_id,configuration_identity,endpoint FROM provider_source WHERE id=?`, run.source.source).Scan(ctx, &source); err != nil {
				t.Fatal(err)
			}
			artist := uuid.NewString()
			key := "artist-discography:" + artist
			op := &persistence.Operation{
				ID: uuid.New(), Kind: "provider_artist_release_browse", State: "queued", Stage: "queued",
				InputSnapshot: json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q,"discography":true,"limit":100}`, artist)),
				Attempt:       1, ProviderSourceID: &run.source.source, ProviderID: &source.ProviderID,
				ProviderConfigurationIdentity: &source.Identity, ProviderEndpoint: source.Endpoint, ProviderCacheKey: &key,
			}
			client := openScanEnqueueRiver(t, db)
			if err := run.repository.CreateOperationAndEnqueue(ctx, op, client, service.ProviderFetchOperationArgs{OperationID: op.ID, Discography: true}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, run.admission.OriginalRunID, op.ID, key).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			epoch, claimed, err := run.repository.ClaimProviderOperationDelivery(ctx, op.ID, 1, *op.RiverJobID)
			if err != nil || !claimed {
				t.Fatalf("claim: %t %v", claimed, err)
			}
			if changed, err := run.repository.TransitionProviderOperationForDelivery(ctx, op.ID, 1, *op.RiverJobID, epoch, func(op *persistence.Operation) error {
				op.State, op.Stage = "running", "fetching"
				return nil
			}); err != nil || !changed {
				t.Fatalf("start: %t %v", changed, err)
			}
			if _, err := db.NewRaw(`INSERT INTO provider_artist_discography
				(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
				VALUES (?,?,?,?,0,now(),'[]','[]',1,now())`, run.source.source, source.ProviderID, source.Identity, artist).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			snapshotKey := persistence.ArtistDiscographyKey{ProviderSourceID: run.source.source, ConfigurationIdentity: source.Identity, ArtistMBID: artist}
			snapshot, err := run.cache.ReadArtistDiscography(ctx, snapshotKey)
			if err != nil || snapshot == nil {
				t.Fatalf("read catalog: %v", err)
			}
			payload, err := json.Marshal(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			receipt := persistence.MatchingArtistResponse{Kind: op.Kind, CacheKey: key, Payload: payload}
			if scenario == "incompatible receipt" {
				receipt.Payload = json.RawMessage(`{"incompatible":true}`)
			}
			raw, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var blocker int
			if err := tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &blocker); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(scenario, "terminal") {
				_, err = tx.NewRaw(`UPDATE matching_provider_dependency SET terminal_outcome='failed',settled_at=now() WHERE request_id=?`, op.ID).Exec(ctx)
			} else {
				_, err = tx.NewRaw(`UPDATE matching_provider_dependency SET accepted_artist_response=?::jsonb WHERE request_id=?`, string(raw), op.ID).Exec(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			var winnerCTID string
			if err := tx.NewRaw(`SELECT ctid::text FROM matching_provider_dependency WHERE request_id=?`, op.ID).Scan(ctx, &winnerCTID); err != nil {
				t.Fatal(err)
			}
			var operationVersion string
			if err := db.NewRaw(`SELECT ctid::text FROM operation WHERE id=?`, op.ID).Scan(ctx, &operationVersion); err != nil {
				t.Fatal(err)
			}
			fence := persistence.ProviderDeliveryFence{OperationID: op.ID, Attempt: 1, RiverJobID: *op.RiverJobID, ExecutionEpoch: epoch}
			captureCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run.cache.CaptureMatchingArtistDiscography(captureCtx, fence, *snapshot) }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				var blocked bool
				err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))
					AND query LIKE '%UPDATE matching_provider_dependency SET accepted_artist_response%')`, blocker).Scan(ctx, &blocked)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("capture returned before dependency lock: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					var query string
					_ = db.NewRaw(`SELECT COALESCE((SELECT query FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)) LIMIT 1),'')`, blocker).Scan(ctx, &query)
					t.Fatalf("capture did not wait for dependency winner; blocked query: %s", query)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if scenario == "terminal rollback" {
				err = tx.Rollback()
			} else {
				err = tx.Commit()
			}
			if err != nil {
				t.Fatal(err)
			}
			err = <-done
			wantError := scenario == "terminal commit" || scenario == "incompatible receipt"
			if (err != nil) != wantError {
				t.Fatalf("capture error=%v, want error=%t", err, wantError)
			}
			var count int
			var operationChanged bool
			if err := db.NewRaw(`SELECT d.receipt_capture_count,o.ctid::text<>?
				FROM provider_artist_discography d JOIN operation o ON o.provider_source_id=d.provider_source_id
				WHERE o.id=? AND d.artist_mbid=?`, operationVersion, op.ID, artist).Scan(ctx, &count, &operationChanged); err != nil {
				t.Fatal(err)
			}
			if scenario == "terminal rollback" {
				if count != 1 || !operationChanged {
					t.Fatalf("capture not committed: count=%d operationChanged=%t", count, operationChanged)
				}
			} else if count != 0 || operationChanged {
				t.Fatalf("loser committed progress: count=%d operationChanged=%t", count, operationChanged)
			}
			var state struct {
				Terminal *string `bun:"terminal_outcome"`
				Receipt  []byte  `bun:"accepted_artist_response"`
				CTID     string  `bun:"tuple_id"`
			}
			if err := db.NewRaw(`SELECT terminal_outcome,accepted_artist_response,ctid::text AS tuple_id
				FROM matching_provider_dependency WHERE request_id=?`, op.ID).Scan(ctx, &state); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "terminal commit":
				if state.Terminal == nil || *state.Terminal != "failed" || len(state.Receipt) != 0 {
					t.Fatalf("terminal winner changed: %+v", state)
				}
			case "terminal rollback":
				if state.Terminal != nil || len(state.Receipt) == 0 {
					t.Fatalf("rollback prevented capture: %+v", state)
				}
				var saved persistence.MatchingArtistResponse
				if err := json.Unmarshal(state.Receipt, &saved); err != nil || !sameJSON(saved.Payload, payload) {
					t.Fatalf("captured receipt=%s err=%v", state.Receipt, err)
				}
			default:
				if state.Terminal != nil || !sameJSON(state.Receipt, raw) || state.CTID != winnerCTID {
					t.Fatalf("receipt winner rewritten or changed: %+v winner ctid=%s", state, winnerCTID)
				}
			}
		})
	}
}
