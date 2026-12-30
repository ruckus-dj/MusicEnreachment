//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

const artistSearchFakeDeadline = 15 * time.Millisecond

func TestMandatoryArtistSearchRetriesPostgreSQL(t *testing.T) {
	t.Parallel()
	sharedDB, sharedRegistry, sharedClient := newProviderRetryStore(t, false)
	for _, tt := range []struct {
		name                string
		statuses            []int
		publicCool          bool
		deferFailures       int
		reservationFailures int
		changeTarget        bool
		changeBeforeReserve bool
		competingCharge     bool
		replay              bool
	}{
		{name: "server error is terminal", statuses: []int{http.StatusServiceUnavailable}},
		{name: "rate limit with retry after is terminal", statuses: []int{http.StatusTooManyRequests}},
		{name: "DNS then accepted empty", statuses: []int{0, http.StatusOK}},
		{name: "HTTP deadline then accepted empty", statuses: []int{-1, http.StatusOK}},
		{name: "three HTTP deadlines", statuses: []int{-1, -1, -1}},
		{name: "unauthorized", statuses: []int{http.StatusUnauthorized}},
		{name: "forbidden", statuses: []int{http.StatusForbidden}},
		{name: "cancelled dispatch", statuses: []int{-2}},
		{name: "configuration changed before dispatch"},
		{name: "target changed before dispatch", changeTarget: true},
		{name: "target changed before reservation", changeBeforeReserve: true},
		{name: "target changed before accepting success", statuses: []int{http.StatusOK}, changeTarget: true},
		{name: "target changed before terminal failure", statuses: []int{http.StatusUnauthorized}, changeTarget: true},
		{name: "target changed before deferral", statuses: []int{0}, changeTarget: true},
		{name: "accepted empty", statuses: []int{http.StatusOK}},
		{name: "rescue after successful dispatch", statuses: []int{http.StatusOK}, replay: true},
		{name: "public cooldown before first dispatch", statuses: []int{http.StatusOK}, publicCool: true},
		{name: "transient journal failure", statuses: []int{0, http.StatusOK}, deferFailures: 1},
		{name: "unconfirmed handoff never repeats HTTP", statuses: []int{0}, deferFailures: 7},
		{name: "reservation rollback retries before one dispatch", statuses: []int{http.StatusOK}, reservationFailures: 1},
		{name: "exhausted reservation retries never dispatch", statuses: []int{http.StatusOK}, reservationFailures: 7},
		{name: "another charge won the same execution", competingCharge: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db, registry, client := sharedDB, sharedRegistry, sharedClient
			public := tt.publicCool || tt.changeBeforeReserve || tt.competingCharge
			// A self-hosted 429 persists Retry-After for the entire origin.
			// Its deadline must not defer parallel scenarios on the shared server.
			serverCooldown := len(tt.statuses) > 0 && tt.statuses[0] == http.StatusTooManyRequests
			if serverCooldown || public || tt.replay || tt.deferFailures > 0 || tt.reservationFailures > 0 ||
				(len(tt.statuses) == 0 && !tt.changeTarget) {
				db, registry, client = newProviderRetryStore(t, public)
			}
			repository := persistence.NewSetupManagerRepository(db)
			requests := 0
			var operationID, runID uuid.UUID
			changeGroupTarget := func() {
				t.Helper()
				if _, err := db.ExecContext(ctx, `UPDATE incoming_matching_generation
					SET high_water=high_water+1 WHERE current_run_id=?`, runID); err != nil {
					t.Fatal(err)
				}
			}
			const seedMBID = "6a097417-63d6-4bdb-b52c-0f559c53c6b8"
			const original = `{"count":1,"offset":0,"created":"2026-01-02T00:00:00Z","artists":[{"id":"` + seedMBID + `","name":"Older"}]}`
			var independent int
			transport := lookupRetryTransport(func(req *http.Request) (*http.Response, error) {
				if tt.replay && req.URL.Query().Get("query") == "artist:Newer" {
					independent++
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(strings.Replace(original, "Older", "Newer", 1)))}, nil
				}
				if tt.publicCool && req.URL.Path == "/ws/2/artist/"+seedMBID {
					return &http.Response{StatusCode: http.StatusTooManyRequests,
						Header: http.Header{"Retry-After": {"90"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
				}
				requests++
				if got := strings.TrimSuffix(req.URL.Path, "/"); got != "/ws/2/artist" {
					t.Fatalf("unexpected request path: %s", got)
				}
				if requests > len(tt.statuses) {
					t.Fatalf("unexpected artist search dispatch %d", requests)
				}
				status := tt.statuses[requests-1]
				var debits int
				if err := db.NewRaw(`SELECT mandatory_artist_search_attempts FROM operation WHERE id=?`, operationID).Scan(req.Context(), &debits); err != nil || debits != requests {
					t.Fatalf("dispatch %d saw %d committed debits, err=%v", requests, debits, err)
				}
				if tt.changeTarget {
					changeGroupTarget()
				}
				switch status {
				case 0:
					return nil, &net.DNSError{Err: "untrusted upstream diagnostic", Name: "provider.invalid", IsTemporary: true}
				case -1:
					deadline, cancel := context.WithTimeout(req.Context(), artistSearchFakeDeadline)
					defer cancel()
					<-deadline.Done()
					return nil, deadline.Err()
				case -2:
					return nil, context.Canceled
				}
				headers := http.Header{"Content-Type": {"application/json"}}
				if status == http.StatusTooManyRequests {
					headers.Set("Retry-After", "90")
				}
				payload := `{"error":"untrusted upstream diagnostic"}`
				if status == http.StatusOK {
					payload = `{"count":0,"offset":0,"created":"2026-01-02T00:00:00Z","artists":[]}`
					if tt.replay {
						payload = original
					}
				}
				return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(payload))}, nil
			})
			cache := persistence.NewProviderCacheRepository(db)
			gateNow := time.Now()
			gate := musicbrainz.NewPublicRateGateWithWaiter(nil, func() time.Time { return gateNow })
			var charged bool
			if tt.changeBeforeReserve || tt.competingCharge {
				gate = musicbrainz.NewPublicRateGateWithWaiter(artistSearchGateWaiter(func() {
					if tt.changeBeforeReserve {
						changeGroupTarget()
						return
					}
					// Win the charge after admission, before the executor locks the operation.
					if err := db.NewRaw(`UPDATE operation SET mandatory_artist_search_attempts=1,
						mandatory_artist_search_last_charged_epoch=provider_execution_epoch
						WHERE id=? AND mandatory_artist_search_attempts=0 AND state='running'
						RETURNING true`, operationID).Scan(ctx, &charged); err != nil {
						t.Fatal(err)
					}
				}), func() time.Time { return gateNow })
			}
			factory := service.NewProviderFactory(registry, gate, nil, &http.Client{Transport: transport}, nil)
			if tt.publicCool {
				provider, err := factory.MusicBrainz(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := provider.LookupArtist(musicbrainz.WithDurableLookupRetries(ctx), seedMBID); !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
					t.Fatalf("seed provider cooldown: %v", err)
				}
			}
			fetch := service.NewProviderFetchService(registry, factory, cache).WithDurableOperations(repository, client)
			op, err := fetch.PrepareOperation(ctx, "artist_search", "artist:Fixture Artist "+uuid.NewString(), 0, 1, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := repository.CreateOperationAndEnqueue(ctx, op, client, service.ProviderFetchOperationArgs{OperationID: op.ID}, nil); err != nil {
				t.Fatal(err)
			}
			operationID = op.ID
			runID = insertMandatoryArtistSearchParent(t, ctx, db, op)
			if tt.deferFailures > 0 {
				failArtistSearchJournalWrites(t, ctx, db, tt.deferFailures, false)
			}
			if tt.reservationFailures > 0 {
				failArtistSearchJournalWrites(t, ctx, db, tt.reservationFailures, true)
			}
			worker := NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(repository, client))
			if tt.replay {
				// Fail the receipt transaction after Complete. An independent
				// observation must retain precedence over the rescued response.
				if _, err := db.ExecContext(ctx, `ALTER TABLE matching_provider_dependency ADD CONSTRAINT reject_receipt
					CHECK (accepted_artist_response IS NULL) NOT VALID`); err != nil {
					t.Fatal(err)
				}
				job := &river.Job[service.ProviderFetchOperationArgs]{
					JobRow: &rivertype.JobRow{ID: *op.RiverJobID, MaxAttempts: 3},
					Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
				}
				if err := runProviderDelivery(t, ctx, db, client, worker, job); !errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) || requests != 1 {
					t.Fatalf("receipt rollback: requests=%d error=%v", requests, err)
				}
				if _, err := db.ExecContext(ctx, `ALTER TABLE matching_provider_dependency DROP CONSTRAINT reject_receipt;
					UPDATE operation SET provider_delivery_claimed_at=clock_timestamp()-interval '6 minutes' WHERE id=?`, op.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := fetch.SearchArtists(ctx, "artist:Newer", 0, 1); err != nil {
					t.Fatal(err)
				}
				rescue := deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
					JobID: job.ID, Attempt: 2, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
				})
				if err := runProviderDelivery(t, rescue, db, client, worker, job); err != nil {
					t.Fatal(err)
				}
				var preserved bool
				if err := db.NewRaw(`SELECT o.state='succeeded' AND o.mandatory_artist_search_attempts=1
					AND o.mandatory_artist_search_last_charged_epoch<o.provider_execution_epoch
					AND o.provider_result_epoch=o.provider_execution_epoch
					AND o.provider_result_order=(d.authority->>'DiscoveryOrder')::bigint
					AND e.fetch_order>o.provider_result_order AND e.name='Newer'
					FROM operation o JOIN provider_musicbrainz_delivery d ON d.job_id=o.river_job_id
					JOIN provider_source_entity e ON e.provider_source_id=o.provider_source_id
					WHERE o.id=? AND d.state='complete' AND e.entity_kind='artist' AND e.provider_key=?`,
					op.ID, seedMBID).Scan(ctx, &preserved); err != nil || !preserved || requests != 1 || independent != 1 {
					t.Fatalf("replayed discovery: preserved=%v requests=%d independent=%d error=%v", preserved, requests, independent, err)
				}
				receipt, err := repository.GetMatchingArtistResponse(ctx, runID, op.ID)
				if err != nil || receipt == nil || !strings.Contains(string(receipt.Payload), "Older") {
					t.Fatalf("missing original mandatory receipt: %v", err)
				}
				return
			}
			if tt.competingCharge {
				job := &river.Job[service.ProviderFetchOperationArgs]{
					JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1, MaxAttempts: 1},
					Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
				}
				err := runProviderDelivery(t, ctx, db, client, worker, job)
				if !charged || !errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) || requests != 0 {
					t.Fatalf("charge fired=%v worker=%v HTTP=%d", charged, err, requests)
				}
				var pending bool
				if err := db.NewRaw(`SELECT o.state='running' AND o.mandatory_artist_search_attempts=1
					AND o.mandatory_artist_search_last_charged_epoch=o.provider_execution_epoch
					AND d.terminal_outcome IS NULL AND d.accepted_artist_response IS NULL
					FROM operation o JOIN matching_provider_dependency d ON d.request_id=o.id
					WHERE o.id=? AND d.parent_run_id=?`, op.ID, runID).Scan(ctx, &pending); err != nil || !pending {
					t.Fatalf("duplicate charge changed winner: pending=%v err=%v", pending, err)
				}
				return
			}
			var advanceGate func()
			if tt.publicCool {
				advanceGate = func() { gateNow = gateNow.Add(91 * time.Second) }
			}
			if len(tt.statuses) == 0 && !tt.changeBeforeReserve {
				if tt.changeTarget {
					changeGroupTarget()
				} else if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://new-provider.invalid"); err != nil {
					t.Fatal(err)
				}
			}
			if len(tt.statuses) == 0 || tt.changeTarget {
				verifyStaleMandatoryArtistSearch(t, ctx, db, client, repository, worker, runID, op, len(tt.statuses), tt.changeBeforeReserve, func() int { return requests })
				return
			}
			foreignID := insertForeignArtistSearchEdge(t, ctx, db, runID, op.ID, *op.ProviderCacheKey)
			verifyMandatoryArtistSearchRetries(t, ctx, db, client, repository, worker, runID, op, tt.statuses, func() int { return requests }, advanceGate, tt.deferFailures, tt.reservationFailures)
			var pending bool
			var wakes int
			if err := db.NewRaw(`SELECT terminal_outcome IS NULL AND accepted_artist_response IS NULL,
				(SELECT count(*) FROM matching_delivery WHERE run_id=?) FROM matching_provider_dependency
				WHERE parent_run_id=? AND request_id=?`, foreignID, foreignID, op.ID).Scan(ctx, &pending, &wakes); err != nil || !pending || wakes != 0 {
				t.Fatalf("marked artist search touched a foreign edge: pending=%v wakes=%d err=%v", pending, wakes, err)
			}
		})
	}
}

type artistSearchGateWaiter func()

func (waiter artistSearchGateWaiter) Wait(context.Context) error {
	waiter()
	return nil
}

func insertForeignArtistSearchEdge(t *testing.T, ctx context.Context, db *bun.DB, runID, childID uuid.UUID, key string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
		VALUES (?, 'matching_evaluation_v1', 'queued', 'queued', '{}'::jsonb);
		INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
			grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
		SELECT ?,?,?,plan_digest,immutable_plan,grouping_revision,grouping_epoch,provider_source_id,
			provider_configuration_identity,'waiting_provider' FROM matching_run WHERE id=?;
		INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`,
		id, id, id, id.String(), runID, id, childID, key); err != nil {
		t.Fatal(err)
	}
	return id
}

func verifyStaleMandatoryArtistSearch(t *testing.T, ctx context.Context, db *bun.DB, client *river.Client[*sql.Tx], repository *persistence.SetupManagerRepository, worker *ProviderFetchWorker, runID uuid.UUID, op *persistence.Operation, wantRequests int, claimedBeforeStale bool, requests func() int) {
	t.Helper()
	before, err := repository.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	job := &river.Job[service.ProviderFetchOperationArgs]{
		JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1, MaxAttempts: 1},
		Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
	}
	err = runProviderDelivery(t, ctx, db, client, worker, job)
	var cancel *river.JobCancelError
	facts, _ := safeDeliveryError(ctx, err)
	if !errors.As(err, &cancel) || facts.HTTPStatus != 0 || facts.Reason != "cancelled" {
		t.Fatalf("stale worker error=%v facts=%+v; want safe River cancellation", err, facts)
	}
	after, err := repository.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.SafeError != nil || after.FinishedAt != nil || after.MandatoryArtistSearchRetryAt != nil ||
		after.MandatoryArtistSearchAttempts != wantRequests || requests() != wantRequests {
		t.Fatalf("stale worker wrote a failure or retry: op=%+v requests=%d", after, requests())
	}
	if wantRequests == 0 && !claimedBeforeStale && (after.State != before.State || after.Stage != before.Stage ||
		after.ProviderDeliveryClaimedAt != nil || after.StartedAt != nil || after.ProviderExecutionEpoch != before.ProviderExecutionEpoch ||
		!after.UpdatedAt.Equal(before.UpdatedAt)) {
		t.Fatalf("stale worker changed operation before dispatch: before=%+v after=%+v", before, after)
	}
	if (wantRequests > 0 || claimedBeforeStale) && (after.State != "running" || after.ProviderDeliveryClaimedAt == nil) {
		t.Fatalf("stale worker transitioned an in-flight child: %+v", after)
	}
	var pending bool
	var wakes int
	if err := db.NewRaw(`SELECT terminal_outcome IS NULL AND accepted_artist_response IS NULL,
		(SELECT count(*) FROM matching_delivery WHERE run_id=?) FROM matching_provider_dependency
		WHERE parent_run_id=? AND request_id=?`, runID, runID, op.ID).Scan(ctx, &pending, &wakes); err != nil || !pending || wakes != 0 {
		t.Fatalf("stale worker changed dependency: pending=%v wakes=%d err=%v", pending, wakes, err)
	}
}

// Provide the exact legacy matching target and generation without starting a
// source-analysis or matching worker.
func insertMandatoryArtistSearchParent(t *testing.T, ctx context.Context, db *bun.DB, op *persistence.Operation) uuid.UUID {
	t.Helper()
	if _, err := db.ExecContext(ctx, `UPDATE operation SET mandatory_artist_search=true WHERE id=?`, op.ID); err != nil {
		t.Fatal(err)
	}
	parent := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
		VALUES (?, 'matching_evaluation_v1', 'queued', 'queued', '{}'::jsonb)`, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
		VALUES (?,?,?,?,jsonb_build_object('intent','automatic_artist_acquisition','mode','automatic','query_descriptor',?::jsonb),0,0,?,?,'waiting_provider')`,
		parent, parent, parent.String(), make([]byte, 32), string(op.InputSnapshot), *op.ProviderSourceID, *op.ProviderConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key)
		VALUES (?,?,?)`, parent, op.ID, *op.ProviderCacheKey); err != nil {
		t.Fatal(err)
	}
	intent, err := json.Marshal(map[string]any{
		"layout_target":    map[string]any{},
		"query_descriptor": op.InputSnapshot,
		"initial_provider_inputs": []persistence.MatchingAcquisitionProviderRequest{{
			OperationID: op.ID, Kind: op.Kind, CacheKey: *op.ProviderCacheKey, Input: op.InputSnapshot,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase)
		VALUES (?,2,?::jsonb,?,'admitted')`, parent, string(intent), make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO artist_search_revision(run_id) VALUES (?) ON CONFLICT (run_id) DO NOTHING`, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		VALUES (?,0,'admitted','{}','{"state":"admitted","canonical_mode":"canonical_artist_v1"}','[]')`, parent); err != nil {
		t.Fatal(err)
	}
	group := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group(id,revision) VALUES (?,'test-group');
		INSERT INTO incoming_matching_generation(group_id,high_water,current_run_id) VALUES (?,1,?);
		INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation) VALUES (?,?,'test-group',1)`,
		group, group, parent, parent, group); err != nil {
		t.Fatal(err)
	}
	return parent
}

func failArtistSearchJournalWrites(t *testing.T, ctx context.Context, db *bun.DB, failures int, reservation bool) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `CREATE SEQUENCE test_artist_journal_writes; CREATE SEQUENCE test_artist_first_retry_at`); err != nil {
		t.Fatal(err)
	}
	// Sequences survive rollback, so the first two schedule writes can be
	// compared even if the first transaction aborts.
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION test_fail_artist_journal() RETURNS trigger LANGUAGE plpgsql AS $$
		DECLARE
			write_number bigint;
			retry_micros bigint;
		BEGIN
			write_number := nextval('test_artist_journal_writes');
			IF NEW.mandatory_artist_search_retry_at IS NOT NULL AND write_number <= 2 THEN
				retry_micros := extract(epoch FROM NEW.mandatory_artist_search_retry_at) * 1000000;
				IF write_number=1 THEN
					PERFORM setval('test_artist_first_retry_at', retry_micros);
				ELSIF retry_micros <> (SELECT last_value FROM test_artist_first_retry_at) THEN
					RAISE EXCEPTION 'retry timestamp changed during journal recovery';
				END IF;
			END IF;
			IF write_number <= ? THEN
				RAISE EXCEPTION USING ERRCODE='40001', MESSAGE='injected artist search journal failure';
			END IF;
			RETURN NEW;
		END $$`, failures); err != nil {
		t.Fatal(err)
	}
	predicate := `OLD.provider_delivery_claimed_at IS NOT NULL AND NEW.provider_delivery_claimed_at IS NULL
		AND NEW.mandatory_artist_search_attempts=1 AND NEW.mandatory_artist_search_retry_at IS NOT NULL`
	if reservation {
		predicate = `OLD.mandatory_artist_search_attempts=0 AND NEW.mandatory_artist_search_attempts=1`
	}
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER test_fail_artist_journal BEFORE UPDATE ON operation FOR EACH ROW
		WHEN (`+predicate+`) EXECUTE FUNCTION test_fail_artist_journal()`); err != nil {
		t.Fatal(err)
	}
}

func verifyMandatoryArtistSearchRetries(t *testing.T, ctx context.Context, db *bun.DB, client *river.Client[*sql.Tx], repository *persistence.SetupManagerRepository, worker *ProviderFetchWorker, runID uuid.UUID, op *persistence.Operation, statuses []int, requests func() int, advanceGate func(), deferFailures, reservationFailures int) {
	t.Helper()
	job := &river.Job[service.ProviderFetchOperationArgs]{
		JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1, MaxAttempts: 1},
		Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
	}
	readBudget := func() (int, *time.Time) {
		t.Helper()
		var attempts int
		var retryAt *time.Time
		if err := db.NewRaw(`SELECT mandatory_artist_search_attempts,mandatory_artist_search_retry_at FROM operation WHERE id=?`, op.ID).Scan(ctx, &attempts, &retryAt); err != nil {
			t.Fatal(err)
		}
		return attempts, retryAt
	}
	assertState := func(wantAttempts int, wantOutcome string, wantWakes int, claimHeld ...bool) {
		t.Helper()
		current, err := repository.GetOperation(ctx, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		attempts, _ := readBudget()
		var outcome string
		var wakes int
		if err := db.NewRaw(`SELECT coalesce(terminal_outcome,'') FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=?`, runID, op.ID).Scan(ctx, &outcome); err != nil {
			t.Fatal(err)
		}
		if err := db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL`, runID).Scan(ctx, &wakes); err != nil {
			t.Fatal(err)
		}
		if attempts != wantAttempts || requests() != wantAttempts || current.Attempt != op.Attempt ||
			current.RiverJobID == nil || *current.RiverJobID != job.ID || outcome != wantOutcome || wakes != wantWakes {
			t.Fatalf("unexpected search settlement: wire=%d attempts=%d outcome=%q wakes=%d op=%+v", requests(), attempts, outcome, wakes, current)
		}
		wantClaim := len(claimHeld) == 1 && claimHeld[0]
		if wantOutcome == "" && (current.State != "running" || current.SafeError != nil || (current.ProviderDeliveryClaimedAt != nil) != wantClaim) {
			t.Fatalf("unexpected operation state after handoff (want claim held=%t): %+v", wantClaim, current)
		}
		if wantOutcome != "" && current.State != wantOutcome {
			t.Fatalf("terminal operation state=%s; want %s", current.State, wantOutcome)
		}
		if current.SafeError != nil && strings.Contains(*current.SafeError, "untrusted upstream diagnostic") {
			t.Fatalf("unsanitized provider diagnostic: %s", *current.SafeError)
		}
	}
	assertHandoff := func(err error, wantReason string) {
		t.Helper()
		if !errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
			t.Fatalf("worker error = %v; want committed handoff", err)
		}
		var next int64
		var reason string
		var attempts int
		if err := db.NewRaw(`SELECT d.job_id,d.reason,d.attempts FROM provider_musicbrainz_delivery d
			JOIN river_job j ON (j.metadata->>'mb_successor')::bigint=d.job_id
			WHERE j.id=? AND d.state='pending' AND d.status=0`, job.ID).Scan(ctx, &next, &reason, &attempts); err != nil ||
			next == job.ID || reason != wantReason || attempts != requests() {
			t.Fatalf("successor=%d reason=%q want %q attempts=%d HTTP=%d err=%v", next, reason, wantReason, attempts, requests(), err)
		}
		if err := worker.Work(ctx, job); err != nil {
			t.Fatalf("lost ACK on superseded job: %v", err)
		}
		job.ID = next
	}
	makeRetryDue := func() {
		t.Helper()
		makeProviderDeliveryDue(t, ctx, db, job.ID)
		if _, err := db.ExecContext(ctx, `UPDATE operation SET mandatory_artist_search_retry_at=clock_timestamp()-interval '1 second' WHERE id=?`, op.ID); err != nil {
			t.Fatal(err)
		}
	}
	recoverUncertainClaim := func(err error, attempts int) {
		t.Helper()
		if !errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
			t.Fatalf("journal recovery lost its cause: %v", err)
		}
		assertState(attempts, "", 0, true)
		if err := runProviderDelivery(t, ctx, db, client, worker, job); err == nil {
			t.Fatal("live claim redelivery was erroneously acknowledged")
		}
		assertState(attempts, "", 0, true)
		if _, err := db.ExecContext(ctx, `UPDATE operation SET provider_delivery_claimed_at=clock_timestamp()-interval '6 minutes' WHERE id=?`, op.ID); err != nil {
			t.Fatal(err)
		}
	}
	if advanceGate != nil {
		assertHandoff(runProviderDelivery(t, ctx, db, client, worker, job), "cooldown")
		assertState(0, "", 0)
		_, retryAt := readBudget()
		if retryAt == nil || time.Until(*retryAt) < time.Minute {
			t.Fatalf("server-directed cooldown deadline = %v; want remaining cooldown", retryAt)
		}
		if err := runProviderDelivery(t, ctx, db, client, worker, job); !errors.Is(err, persistence.ErrMandatoryArtistSearchTooEarly) {
			t.Fatalf("early delivery returned %v", err)
		}
		assertState(0, "", 0)
		advanceGate()
		makeRetryDue()
	}
	if reservationFailures == 7 {
		recoverUncertainClaim(runProviderDelivery(t, ctx, db, client, worker, job), 0)
	}
	for i, status := range statuses {
		before := time.Now()
		workCtx := ctx
		var stamp deliverydiagnostic.ExecutionStamp
		if i == len(statuses)-1 && status == -1 {
			// Run the final timeout with an exact River identity so settlement
			// must commit the diagnostic together with the failed operation.
			stamp = deliverydiagnostic.ExecutionStamp{
				JobID: job.ID, Attempt: job.Attempt, AttemptedAt: before.UTC().Truncate(time.Microsecond),
			}
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running', attempt=?, attempted_at=? WHERE id=?`,
				stamp.Attempt, stamp.AttemptedAt, stamp.JobID); err != nil {
				t.Fatal(err)
			}
			workCtx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
		}
		err := runProviderDelivery(t, workCtx, db, client, worker, job)
		if i == 0 && reservationFailures > 0 {
			var writes int
			if err := db.NewRaw(`SELECT last_value FROM test_artist_journal_writes`).Scan(ctx, &writes); err != nil || writes != reservationFailures+1 {
				t.Fatalf("reservation writes = %d, want %d: %v", writes, reservationFailures+1, err)
			}
		}
		if i == 0 && deferFailures > 0 {
			var writes int
			if err := db.NewRaw(`SELECT last_value FROM test_artist_journal_writes`).Scan(ctx, &writes); err != nil || writes != min(deferFailures+1, 7) {
				t.Fatalf("unexpected journal attempts: %d: %v", writes, err)
			}
			if deferFailures == 7 {
				recoverUncertainClaim(err, 1)
				if err := runProviderDelivery(t, ctx, db, client, worker, job); !errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) || requests() != 1 {
					t.Fatalf("unresolved reservation allowed another dispatch: %v", err)
				}
				return
			}
		}
		if i == len(statuses)-1 {
			if err != nil {
				attempts, retryAt := readBudget()
				t.Fatalf("terminal delivery returned %v: HTTP=%d want %d attempts=%d retryAt=%v", err, requests(), i+1, attempts, retryAt)
			}
			outcome := "failed"
			if status == http.StatusOK {
				outcome = "succeeded"
			}
			assertState(i+1, outcome, 1)
			if stamp.Valid() {
				var payload string
				if err := db.NewRaw(`SELECT facts::text FROM operation_delivery_diagnostic
					WHERE operation_id=? AND operation_attempt=? AND river_job_id=? AND river_attempt=? AND river_attempted_at=?
					AND business_failed AND terminal_failure`, op.ID, op.Attempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &payload); err != nil {
					t.Fatal(err)
				}
				var facts deliverydiagnostic.Facts
				if err := json.Unmarshal([]byte(payload), &facts); err != nil {
					t.Fatal(err)
				}
				if facts.Reason != "http_deadline" || facts.HTTPStatus != 0 ||
					facts.DurationMS == nil || *facts.DurationMS < int(artistSearchFakeDeadline.Milliseconds()) ||
					*facts.DurationMS >= int(musicbrainz.RequestTimeout.Milliseconds()) ||
					facts.DurationBasis != deliverydiagnostic.DurationBasisHTTPExchange ||
					strings.Contains(payload, "provider.invalid") {
					t.Fatalf("unexpected stored terminal timeout diagnostic: %s", payload)
				}
			}
			if status == http.StatusOK {
				response, err := repository.GetMatchingArtistResponse(ctx, runID, op.ID)
				var payload struct{ Artists []json.RawMessage }
				if err != nil || response == nil || json.Unmarshal(response.Payload, &payload) != nil || payload.Artists == nil || len(payload.Artists) != 0 {
					t.Fatalf("valid empty result did not leave accepted matching evidence: result=%+v err=%v", response, err)
				}
			}
			if err := worker.Work(ctx, job); err != nil {
				t.Fatalf("redeliver terminal operation: %v", err)
			}
			assertState(i+1, outcome, 1)
			return
		}

		reason := "network_failure"
		if status == -1 {
			reason = "http_deadline"
		}
		assertHandoff(err, reason)
		assertState(i+1, "", 0)
		_, retryAt := readBudget()
		minimum, jitterCap := 5*time.Second, 500*time.Millisecond
		if i == 1 {
			minimum, jitterCap = 30*time.Second, 3*time.Second
		}
		// Allow PostgreSQL timestamp rounding, but not another jitter sample.
		if retryAt == nil || retryAt.Before(before.Add(minimum-time.Millisecond)) ||
			retryAt.After(time.Now().Add(minimum+jitterCap+time.Millisecond)) {
			t.Fatalf("retry %d at %v; want %s plus up to %s jitter", i+1, retryAt, minimum, jitterCap)
		}
		if err := runProviderDelivery(t, ctx, db, client, worker, job); !errors.Is(err, persistence.ErrMandatoryArtistSearchTooEarly) {
			t.Fatalf("early delivery returned %v", err)
		}
		assertState(i+1, "", 0)
		if _, unchanged := readBudget(); unchanged == nil || !unchanged.Equal(*retryAt) {
			t.Fatalf("early redelivery moved persisted retry deadline: %v -> %v", retryAt, unchanged)
		}
		// Make only the stored schedule due. No process sleep or clock reset.
		makeRetryDue()
	}
}
