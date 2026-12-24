//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/jobfixture"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type manualCacheReuseRiverInserter struct {
	client persistence.RiverInserter
}

func (inserter *manualCacheReuseRiverInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, options *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if inserter.client == nil {
		return nil, fmt.Errorf("manual cache reuse River client is not ready")
	}
	return inserter.client.InsertTx(ctx, tx, args, options)
}

func TestManualLookupCacheReuseRunsProviderWorkerAndSealsExactResponsePostgreSQL(t *testing.T) {
	testManualLookupCacheReuseWorker(t, manualLookupWorkerScenario{})
}

func TestManualLookupCacheReuseRetriesWakeDeadlockPostgreSQL(t *testing.T) {
	testManualLookupCacheReuseWorker(t, manualLookupWorkerScenario{rollbackWake: true})
}

func TestManualLookupCorruptPregapProjectionFailsClosedPostgreSQL(t *testing.T) {
	testManualLookupCacheReuseWorker(t, manualLookupWorkerScenario{stalePregap: true})
}

func TestManualLookupRawCacheWithoutCanonicalReadinessFetchesPostgreSQL(t *testing.T) {
	testManualLookupCacheReuseWorker(t, manualLookupWorkerScenario{missingCanonical: true})
}

func TestManualLookupWorkerReplaysUnsettledCaptureAfterReplacementPostgreSQL(t *testing.T) {
	testManualLookupCacheReuseWorker(t, manualLookupWorkerScenario{replayAfterReplacement: true})
}

func TestManualLookupSelectedReleaseChangesBeforePublicationPostgreSQL(t *testing.T) {
	testManualLookupCacheReuseWorker(t, manualLookupWorkerScenario{changeBeforePublish: true})
}

func TestManualLookupPublicationTakesMutationGateBeforeProviderSourcePostgreSQL(t *testing.T) {
	testManualLookupCacheReuseWorker(t, manualLookupWorkerScenario{checkPublicationLockOrder: true})
}

type manualLookupWorkerScenario struct {
	stalePregap               bool
	replayAfterReplacement    bool
	changeBeforePublish       bool
	checkPublicationLockOrder bool
	missingCanonical          bool
	rollbackWake              bool
}

func testManualLookupCacheReuseWorker(t *testing.T, scenario manualLookupWorkerScenario) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	fixture := newIncomingMatchFixture(t, ctx, db)
	selected := uuid.MustParse(fixture.releaseKeys[0])

	var requests atomic.Int32
	var networkPayload json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(networkPayload)
	}))
	defer server.Close()

	repository := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := cache.ResolveMusicBrainzSource(ctx, server.URL+"/ws/2", config.Identity)
	if err != nil {
		t.Fatalf("resolve configured MusicBrainz source: %v", err)
	}
	cacheKey := "release-lookup:" + selected.String()
	payloadA := json.RawMessage(`{"id":"` + selected.String() + `","title":"Fixture Album","artist-credit":[{"name":"Fixture Artist","artist":{"id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","name":"Fixture Artist"}}],"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","position":1,"title":"Fixture Track","number":"1","recording":{"id":"dddddddd-dddd-4ddd-8ddd-dddddddddddd","title":"Fixture Track"}}]}]}`)
	if scenario.stalePregap {
		pregap := `"pregap":{"id":"eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee","position":0,"number":"0","title":"Hidden","recording":{"id":"ffffffff-ffff-4fff-8fff-ffffffffffff","title":"Hidden"}},`
		payloadA = json.RawMessage(strings.Replace(string(payloadA), `"tracks":[`, pregap+`"tracks":[`, 1))
	}
	networkPayload = payloadA
	ticket, err := cache.BeginRefresh(ctx, source.ID, cacheKey, config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payloadA, Graph: fixture.graph,
	}); err != nil {
		t.Fatalf("prepopulate complete accepted release response: %v", err)
	}
	if scenario.stalePregap {
		var before []byte
		if err := db.NewRaw(`SELECT fields FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, selected.String()).Scan(ctx, &before); err != nil {
			t.Fatal(err)
		}
		var projection struct {
			Tracks []persistence.ProviderNormalizedTrack `json:"normalized_tracks"`
		}
		if err := json.Unmarshal(before, &projection); err != nil || len(projection.Tracks) != 1 || projection.Tracks[0].DisplayedNumber == "0" {
			t.Fatalf("fixture does not contain stale projection: %s err=%v", before, err)
		}
	}
	acceptedResponse, err := cache.GetCurrentCachedResponse(ctx, source.ID, cacheKey, config.Identity)
	if err != nil || acceptedResponse == nil {
		t.Fatalf("read accepted cache response: response=%+v err=%v", acceptedResponse, err)
	}
	payloadA = acceptedResponse.Payload
	if scenario.missingCanonical {
		if _, err := db.NewRaw(`UPDATE provider_response_cache SET accepted_generation=NULL, accepted_payload_sha256=NULL,
			accepted_configuration_identity=NULL WHERE provider_source_id=? AND cache_key=?`, source.ID, cacheKey).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		response, err := cache.GetCurrentCachedResponse(ctx, source.ID, cacheKey, config.Identity)
		if err != nil || response != nil {
			t.Fatalf("unaccepted cache response = %+v, %v; want miss", response, err)
		}
	}

	grouping := persistence.NewIncomingGroupingRepository(db)
	state, err := grouping.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	group := fixture.group
	requestID, childID := uuid.New(), uuid.New()
	identity := config.Identity
	child := persistence.MatchingProviderRequest{
		Operation: &persistence.Operation{
			ID: childID, Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot:    json.RawMessage(`{"schema_version":1,"mbid":"` + selected.String() + `"}`),
			ProviderSourceID: &source.ID, ProviderID: &source.ProviderID, ProviderEndpoint: source.Endpoint,
			ProviderConfigurationIdentity: &identity, ProviderCacheKey: &cacheKey,
		},
		Args: service.ProviderFetchOperationArgs{OperationID: childID},
	}
	plan := persistence.ManualMatchingRunPlan{
		GroupingEpoch: state.Revision, PolicyVersion: matching.MatchingPolicyVersion,
		Plan:          json.RawMessage(`{"schema_version":1,"mode":"manual_review"}`),
		GroupContext:  manualGroupContext(t, group),
		SourceContext: json.RawMessage(`{"provider_id":"` + source.ProviderID.String() + `","provider_source_id":"` + source.ID.String() + `","endpoint":"` + source.Endpoint + `","configuration_identity":"` + identity + `"}`),
	}
	riverInserter := &manualCacheReuseRiverInserter{}
	operations := service.NewOperationsWithRiver(repository, riverInserter)
	factory := service.NewProviderFactory(registry, nil, nil, server.Client(), nil)
	fetch := service.NewProviderFetchService(registry, factory, cache)
	providerWorker := jobs.NewProviderFetchWorker(fetch, operations)
	matchingWorker := jobs.NewMatchingEvaluationWorker(repository,
		service.NewMatchingEvaluationService(service.NewIncomingGroups(grouping), grouping, cache,
			persistence.NewIncomingMatchCandidateRepository(db), registry), operations)
	client, listenerPool, err := jobfixture.PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, providerWorker)
		river.AddWorker(workers, jobs.NewProviderArtistCardWorker(fetch))
		river.AddWorker(workers, matchingWorker)
	})
	if err != nil {
		t.Fatalf("prepare registered provider worker: %v", err)
	}
	t.Cleanup(listenerPool.Close)
	riverInserter.client = client
	fetch.WithDurableOperations(repository, client)
	parent, err := repository.AdmitManualReleaseMatchingRun(ctx, client, requestID, group.ID, group.Revision, nil, selected, child, plan)
	if err != nil {
		t.Fatalf("admit manual release lookup: %v", err)
	}
	if parent.RiverJobID == nil || child.Operation.RiverJobID == nil {
		t.Fatal("manual admission did not enqueue parent and lookup jobs")
	}

	if scenario.rollbackWake {
		injectProviderWakeRollback(t, db)
		stamp := deliverydiagnostic.ExecutionStamp{JobID: *child.Operation.RiverJobID, Attempt: 1}
		if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now()
			WHERE id=? RETURNING attempted_at`, stamp.JobID).Scan(ctx, &stamp.AttemptedAt); err != nil {
			t.Fatal(err)
		}
		ctx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
	}

	var originalProjection []byte
	var replacementResponse *persistence.ProviderCachedResponse
	if scenario.replayAfterReplacement {
		failing := &failMatchingWakeInserter{delegate: client, fail: true}
		riverInserter.client = failing
		job := &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: &rivertype.JobRow{ID: *child.Operation.RiverJobID, Attempt: 1},
			Args:   service.ProviderFetchOperationArgs{OperationID: childID},
		}
		firstErr := providerWorker.Work(ctx, job)
		if firstErr == nil {
			t.Fatal("expected settlement failure after accepting manual lookup")
		}
		var before struct {
			Payload    []byte `bun:"payload_sha256"`
			Projection []byte `bun:"projection_sha256"`
		}
		if err := db.NewRaw(`SELECT payload_sha256,projection_sha256 FROM manual_matching_lookup_seal
			WHERE request_id=? AND sealed_at IS NULL`, requestID).Scan(ctx, &before); err != nil {
			t.Fatalf("read unsettled accepted receipt: %v (worker error: %v, requests=%d)", err, firstErr, requests.Load())
		}
		originalProjection = before.Projection
		digest := sha256.Sum256(payloadA)
		if string(before.Payload) != string(digest[:]) || requests.Load() != 0 {
			t.Fatalf("first worker did not accept A: digest=%x requests=%d", before.Payload, requests.Load())
		}
		operation, err := repository.GetOperation(ctx, childID)
		if err != nil {
			t.Fatal(err)
		}
		staleFence := persistence.ProviderDeliveryFence{OperationID: childID, Attempt: operation.Attempt,
			RiverJobID: *operation.RiverJobID, ExecutionEpoch: operation.ProviderExecutionEpoch + 1}
		if _, err := cache.ReplayManualLookupCapture(ctx, staleFence); err == nil {
			t.Fatal("stale manual replay delivery was accepted")
		}

		payloadB := json.RawMessage(strings.Replace(string(payloadA), `"title": "Fixture Album"`, `"title": "Replacement Album"`, 1))
		if string(payloadB) == string(payloadA) {
			t.Fatal("replacement payload did not change")
		}
		graphB, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payloadB}})
		if err != nil {
			t.Fatal(err)
		}
		replacement, err := cache.BeginRefresh(ctx, source.ID, cacheKey, identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: replacement, FetchedAt: time.Now().UTC(), Payload: payloadB, Graph: graphB,
		}); err != nil {
			t.Fatalf("replace live cache with B: %v", err)
		}
		live, err := cache.GetCurrentCachedResponse(ctx, source.ID, cacheKey, identity)
		if err != nil || live == nil || string(live.Payload) == string(payloadA) {
			t.Fatalf("live cache did not change from A: response=%+v err=%v", live, err)
		}
		replacementResponse = live
		// Expire the original claim to model River redelivery after a lost worker.
		if _, err := db.NewRaw(`UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, childID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		riverInserter.client = client
	}

	workerStarted := time.Now()
	if err := providerWorker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
		JobRow: &rivertype.JobRow{ID: *child.Operation.RiverJobID, Attempt: 1},
		Args:   service.ProviderFetchOperationArgs{OperationID: childID},
	}); err != nil {
		t.Fatalf("run admitted cache-hit provider job: %v", err)
	}
	workerFinished := time.Now()
	completed, err := repository.GetOperation(ctx, childID)
	if err != nil {
		t.Fatal(err)
	}
	if scenario.stalePregap {
		if completed.State != "failed" || requests.Load() != 0 {
			t.Fatalf("corrupt projection: state=%q requests=%d", completed.State, requests.Load())
		}
		var seals int
		if err := db.NewRaw(`SELECT count(*) FROM manual_matching_lookup_seal WHERE request_id=?`, requestID).Scan(ctx, &seals); err != nil || seals != 0 {
			t.Fatalf("corrupt projection captured %d seals: %v", seals, err)
		}
		return
	}
	if scenario.missingCanonical {
		if completed.State != "succeeded" || completed.Stage != "provider_response_saved" || requests.Load() != 1 {
			t.Fatalf("missing canonical readiness: state=%q stage=%q requests=%d", completed.State, completed.Stage, requests.Load())
		}
		return
	}
	wantStage := "provider_cache_reused"
	if scenario.replayAfterReplacement {
		wantStage = "provider_result_reused"
	}
	if completed.State != "succeeded" || completed.Stage != wantStage {
		t.Fatalf("operation completion = state %q stage %q; want succeeded/%s", completed.State, completed.Stage, wantStage)
	}
	// finished_at is a PostgreSQL timestamptz, which stores only an absolute
	// instant; pgx decodes it in the session's local zone, so its Location is
	// not part of the contract. Assert the instant is present and falls inside
	// the window the worker actually ran in.
	if completed.FinishedAt == nil || completed.FinishedAt.IsZero() {
		t.Fatalf("cache reuse operation finished_at = %v; want a non-zero completion instant", completed.FinishedAt)
	}
	if completed.FinishedAt.Before(workerStarted) || completed.FinishedAt.After(workerFinished) {
		t.Fatalf("cache reuse finished_at %v outside worker window [%v, %v]", completed.FinishedAt, workerStarted, workerFinished)
	}
	wantRequests := int32(0)
	if scenario.stalePregap {
		wantRequests = 1
	}
	if requests.Load() != wantRequests {
		t.Fatalf("delivery made %d provider HTTP requests, want %d", requests.Load(), wantRequests)
	}
	if scenario.rollbackWake {
		var verified bool
		err := db.NewRaw(`SELECT
			(SELECT last_value=2 FROM provider_wake_attempts)
			AND (SELECT provider_wake_generation=1 FROM matching_run WHERE id=?)
			AND (SELECT count(*)=1 FROM matching_delivery WHERE run_id=? AND river_job_id<>?)
			AND (SELECT count(*)=1 FROM river_job WHERE kind='matching_evaluation_v1'
				AND args=jsonb_build_object('operation_id',?::text) AND id<>?)
			AND (SELECT metadata->'melotrove_provider_transition' @> '{"epoch":1,"state":"succeeded","attempt":1}'::jsonb
				FROM river_job WHERE id=?)
			AND NOT EXISTS (SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?)`,
			parent.ID, parent.ID, *parent.RiverJobID, parent.ID, *parent.RiverJobID,
			*child.Operation.RiverJobID, childID).Scan(ctx, &verified)
		if err != nil || !verified || completed.ProviderExecutionEpoch != 1 {
			t.Fatalf("retried settlement: verified=%t epoch=%d err=%v", verified, completed.ProviderExecutionEpoch, err)
		}
	}

	var seal struct {
		Payload    []byte `bun:"payload_sha256"`
		Projection []byte `bun:"projection_sha256"`
	}
	if err := db.NewRaw(`SELECT payload_sha256,projection_sha256 FROM manual_matching_lookup_seal WHERE request_id=? AND sealed_at IS NOT NULL`, requestID).Scan(ctx, &seal); err != nil {
		t.Fatalf("read captured cache receipt: %v", err)
	}
	wantDigest := sha256.Sum256(payloadA)
	if string(seal.Payload) != string(wantDigest[:]) {
		t.Fatalf("sealed payload digest %x, want accepted cached response A %x", seal.Payload, wantDigest)
	}
	if scenario.replayAfterReplacement {
		if string(seal.Projection) != string(originalProjection) {
			t.Fatalf("replayed receipt projection changed: got %x want %x", seal.Projection, originalProjection)
		}
		live, err := cache.GetCurrentCachedResponse(ctx, source.ID, cacheKey, identity)
		if err != nil || live == nil || string(live.Payload) != string(replacementResponse.Payload) ||
			live.Generation != replacementResponse.Generation || live.FetchedAt == nil || replacementResponse.FetchedAt == nil ||
			!live.FetchedAt.Equal(*replacementResponse.FetchedAt) {
			t.Fatalf("manual replay changed replacement cache: response=%+v err=%v", live, err)
		}
		snapshot, exists, err := repository.GetManualReleaseMatchingRun(ctx, requestID)
		if err != nil || !exists || snapshot.Pending {
			t.Fatalf("read settled manual run: exists=%t snapshot=%+v err=%v", exists, snapshot, err)
		}
		evaluator := service.NewMatchingEvaluationService(service.NewIncomingGroups(grouping), grouping, cache,
			persistence.NewIncomingMatchCandidateRepository(db), registry)
		if _, err := evaluator.PrepareManualReleaseLookup(ctx, snapshot); err == nil || !strings.Contains(err.Error(), "canonical receipt is stale") {
			t.Fatalf("manual evaluation did not reject stale A against replacement B: %v", err)
		}
	}

	if !scenario.stalePregap && !scenario.replayAfterReplacement {
		// A new raw receipt with identical canonical content must not prevent
		// the captured manual proposal from being published.
		payloadB := json.RawMessage(string(payloadA[:len(payloadA)-1]) + `,"fixture":"equivalent"}`)
		replacement, err := cache.BeginRefresh(ctx, source.ID, cacheKey, identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: replacement, FetchedAt: time.Now().UTC(), Payload: payloadB, Graph: fixture.graph,
		}); err != nil {
			t.Fatal(err)
		}
		var wakeID int64
		if err := db.NewRaw(`SELECT river_job_id FROM matching_delivery WHERE run_id=? AND river_job_id<>? ORDER BY river_job_id DESC LIMIT 1`, parent.ID, *parent.RiverJobID).Scan(ctx, &wakeID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, wakeID); err != nil {
			t.Fatal(err)
		}
		if scenario.checkPublicationLockOrder {
			snapshot, exists, err := repository.GetManualReleaseMatchingRun(ctx, requestID)
			if err != nil || !exists {
				t.Fatalf("read manual receipt: exists=%t err=%v", exists, err)
			}
			evaluator := service.NewMatchingEvaluationService(service.NewIncomingGroups(grouping), grouping, cache,
				persistence.NewIncomingMatchCandidateRepository(db), registry)
			prepared, err := evaluator.PrepareManualReleaseLookup(ctx, snapshot)
			if err != nil {
				t.Fatalf("prepare manual proposal: %v", err)
			}
			claim, outcome, err := repository.ClaimMatchingDelivery(ctx, parent.ID, parent.Attempt, wakeID, 1)
			if err != nil || outcome != persistence.MatchingDeliveryClaimed {
				t.Fatalf("claim matching delivery: outcome=%v err=%v", outcome, err)
			}
			testCtx, testCancel := context.WithTimeout(ctx, 10*time.Second)
			defer testCancel()
			gate, err := db.BeginTx(testCtx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Rollback()
			// These are the production toolsCoordinationNamespace and
			// sourceFingerprintMutationGateKey advisory-lock keys.
			if _, err := gate.ExecContext(testCtx, `SELECT pg_advisory_xact_lock(?, ?)`, int32(0x4d545256), int32(4)); err != nil {
				t.Fatal(err)
			}
			var gatePID int
			if err := gate.QueryRowContext(testCtx, `SELECT pg_backend_pid()`).Scan(&gatePID); err != nil {
				t.Fatal(err)
			}
			type publishResult struct {
				published bool
				err       error
			}
			result := make(chan publishResult, 1)
			go func() {
				published, err := evaluator.PublishForDelivery(testCtx, repository, prepared, parent.ID, parent.Attempt, wakeID, claim.ExecutionEpoch)
				result <- publishResult{published, err}
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waiting bool
				err := db.NewRaw(`SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))
					  AND wait_event='advisory' AND query LIKE '%pg_advisory_xact_lock%'
				)`, gatePID).Scan(testCtx, &waiting)
				if err != nil {
					t.Fatalf("inspect blocked publisher: %v", err)
				}
				if waiting {
					break
				}
				select {
				case res := <-result:
					t.Fatalf("publication finished before waiting on mutation gate: %+v", res)
				case <-testCtx.Done():
					t.Fatalf("publisher did not wait on mutation gate: %v", testCtx.Err())
				case <-ticker.C:
				}
			}
			var lockedID uuid.UUID
			if err := gate.QueryRowContext(testCtx, `SELECT id FROM provider_source WHERE id=? FOR UPDATE NOWAIT`, source.ID).Scan(&lockedID); err != nil {
				t.Fatalf("publisher locked provider source before mutation gate: %v", err)
			}
			if err := gate.Rollback(); err != nil {
				t.Fatalf("release mutation gate: %v", err)
			}
			select {
			case res := <-result:
				if res.err != nil || !res.published {
					t.Fatalf("publication after gate release: %+v", res)
				}
			case <-testCtx.Done():
				t.Fatalf("publication did not finish after gate release: %v", testCtx.Err())
			}
			header, _, err := persistence.NewIncomingMatchCandidateRepository(db).Get(ctx, group.ID)
			if err != nil || header == nil || header.CanonicalDependencies == nil {
				t.Fatalf("published proposal missing canonical dependencies: header=%+v err=%v", header, err)
			}
			return
		}
		if scenario.changeBeforePublish {
			snapshot, exists, err := repository.GetManualReleaseMatchingRun(ctx, requestID)
			if err != nil || !exists {
				t.Fatalf("read manual receipt: exists=%t err=%v", exists, err)
			}
			evaluator := service.NewMatchingEvaluationService(service.NewIncomingGroups(grouping), grouping, cache,
				persistence.NewIncomingMatchCandidateRepository(db), registry)
			prepared, err := evaluator.PrepareManualReleaseLookup(ctx, snapshot)
			if err != nil {
				t.Fatalf("prepare manual proposal: %v", err)
			}
			claim, outcome, err := repository.ClaimMatchingDelivery(ctx, parent.ID, parent.Attempt, wakeID, 1)
			if err != nil || outcome != persistence.MatchingDeliveryClaimed {
				t.Fatalf("claim matching delivery: outcome=%v err=%v", outcome, err)
			}
			var sealedCanonical string
			if err := db.NewRaw(`SELECT canonical_dependencies::text FROM manual_matching_lookup_seal WHERE request_id=?`, requestID).Scan(ctx, &sealedCanonical); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE manual_matching_lookup_seal SET canonical_dependencies=NULL WHERE request_id=?`, requestID); err != nil {
				t.Fatal(err)
			}
			published, err := evaluator.PublishForDelivery(ctx, repository, prepared, parent.ID, parent.Attempt, wakeID, claim.ExecutionEpoch)
			if published || !errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) {
				t.Fatalf("legacy receipt publication: published=%t err=%v", published, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE manual_matching_lookup_seal SET canonical_dependencies=?::jsonb WHERE request_id=?`, sealedCanonical, requestID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET name='Changed',content_revision=content_revision+1 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, selected.String()); err != nil {
				t.Fatal(err)
			}
			published, err = evaluator.PublishForDelivery(ctx, repository, prepared, parent.ID, parent.Attempt, wakeID, claim.ExecutionEpoch)
			if published || !errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) {
				t.Fatalf("changed selected release publication: published=%t err=%v", published, err)
			}
			header, _, err := persistence.NewIncomingMatchCandidateRepository(db).Get(ctx, group.ID)
			if err != nil || header != nil {
				t.Fatalf("stale manual proposal was published: header=%+v err=%v", header, err)
			}
			return
		}
		if err := matchingWorker.Work(ctx, &river.Job[service.MatchingEvaluationOperationArgs]{
			JobRow: &rivertype.JobRow{ID: wakeID, Attempt: 1},
			Args:   service.MatchingEvaluationOperationArgs{OperationID: parent.ID},
		}); err != nil {
			t.Fatalf("publish manual proposal after equivalent refresh: %v", err)
		}
		header, _, err := persistence.NewIncomingMatchCandidateRepository(db).Get(ctx, group.ID)
		if err != nil || header == nil || header.CanonicalDependencies == nil {
			state, _ := repository.GetOperation(ctx, parent.ID)
			t.Fatalf("manual proposal was not published with canonical dependencies: header=%+v operation=%+v err=%v", header, state, err)
		}
		if err := repository.DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		db = testpostgres.Reopen(t, db)
		repository = persistence.NewSetupManagerRepository(db)
		if _, err := repository.GetOperation(ctx, childID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("completed lookup still present: %v", err)
		}
		snapshot, exists, err := repository.GetManualReleaseMatchingRun(ctx, requestID)
		if err != nil || !exists || snapshot.Pending || snapshot.CanonicalDependencies == nil ||
			snapshot.AcceptedPayloadSHA256 != fmt.Sprintf("%x", seal.Payload) {
			t.Fatalf("lost sealed manual response after cleanup: exists=%t err=%v", exists, err)
		}
		reopened, _, err := persistence.NewIncomingMatchCandidateRepository(db).Get(ctx, group.ID)
		if err != nil || reopened == nil || reopened.EvaluationRevision != header.EvaluationRevision || requests.Load() != wantRequests {
			t.Fatalf("manual result changed after cleanup: requests=%d err=%v", requests.Load(), err)
		}
	}
}

func injectProviderWakeRollback(t *testing.T, db *bun.DB) {
	t.Helper()
	// A sequence counts both attempts because PostgreSQL does not roll back nextval.
	if _, err := db.ExecContext(t.Context(), `
		CREATE SEQUENCE provider_wake_attempts;
		CREATE FUNCTION inject_provider_wake_rollback() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('provider_wake_attempts') = 1 THEN
				RAISE EXCEPTION USING ERRCODE='40P01', MESSAGE='injected provider wake deadlock';
			END IF;
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER inject_provider_wake_rollback BEFORE UPDATE OF provider_wake_generation ON matching_run
		FOR EACH ROW EXECUTE FUNCTION inject_provider_wake_rollback()
	`); err != nil {
		t.Fatal(err)
	}
}
