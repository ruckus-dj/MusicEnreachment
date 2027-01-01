//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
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
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Manual deliveries share an insert-only River client. Each operation has
// its own cache key and parent. Cases changing global policy or schema need
// a separate database.
func newProviderRetryStore(t *testing.T, public bool) (*bun.DB, *settings.Registry, *river.Client[*sql.Tx]) {
	t.Helper()
	db := testpostgres.OpenMigratedWithRiver(t)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	mode, endpoint := "self-hosted", "https://provider.invalid"
	if public {
		mode, endpoint = "public", musicbrainz.OfficialWebsite
	}
	if err := registry.SetMusicBrainzConfig(t.Context(), mode, endpoint); err != nil {
		t.Fatal(err)
	}
	client, pool, err := PrepareWithWorkers(t.Context(), testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &ttlDiscardWorker{})
		river.AddWorker(workers, &terminalMatchingWakeWorker{})
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return db, registry, client
}

// Drive the production executor against a real River claim without starting
// a scheduler or sleeping through provider deadlines.
func runProviderDelivery(t *testing.T, ctx context.Context, db *bun.DB, client *river.Client[*sql.Tx], worker *ProviderFetchWorker, job *river.Job[service.ProviderFetchOperationArgs]) error {
	t.Helper()
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok {
		stamp = deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: 1, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond)}
		ctx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running', attempt=?, attempted_at=?, max_attempts=? WHERE id=?`,
		stamp.Attempt, stamp.AttemptedAt, job.MaxAttempts, job.ID); err != nil {
		t.Fatal(err)
	}
	row, err := client.JobGet(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	job.JobRow = row
	ctx, err = WithMusicBrainzDelivery(ctx, db, client, row)
	if err != nil {
		return err
	}
	return worker.Work(ctx, job)
}

func makeProviderDeliveryDue(t *testing.T, ctx context.Context, db *bun.DB, id int64) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET scheduled_at=clock_timestamp(), state='available'
		WHERE id=? AND state IN ('scheduled','running');
		UPDATE provider_musicbrainz_delivery SET scheduled_at=clock_timestamp() WHERE job_id=? AND state='pending'`, id, id); err != nil {
		t.Fatal(err)
	}
}

func TestProviderFetchLookupRetryPostgreSQL(t *testing.T) {
	// Negative statuses model deliveries that do not contact the provider.
	const (
		configurationChanged = -1
		cooling              = -2
		pausedExpired        = -3
	)
	t.Parallel()
	sharedDB, sharedRegistry, sharedClient := newProviderRetryStore(t, false)
	for _, tt := range []struct {
		name        string
		statuses    []int
		maxAttempts int
		stage       string
		safeReason  string
		retryAfter  time.Duration
	}{
		{"timeout recovers", []int{0, http.StatusOK}, 25, "provider_response_saved", "", 0},
		{"pause outlasts lookup window", []int{0, pausedExpired}, 25, "provider_fetch_failed", "retry window expired", 0},
		{"timeouts exhaust application budget", []int{0, 0, 0}, 25, persistence.MusicBrainzUnavailableStage, "timed out", 0},
		{"timeouts exhaust smaller River budget", []int{0, 0}, 2, persistence.MusicBrainzUnavailableStage, "timed out", 0},
		{"server error is terminal", []int{503}, 25, persistence.MusicBrainzUnavailableStage, "HTTP 503", 0},
		{"rate limit is terminal", []int{429}, 2, persistence.MusicBrainzUnavailableStage, "HTTP 429", 0},
		{"not found is terminal", []int{404}, 25, "provider_entity_not_found", "no longer returns", 0},
		{"invalid payload is terminal", []int{http.StatusOK}, 25, "provider_fetch_failed", "invalid response", 0},
		{"configuration change fences retry", []int{0, configurationChanged}, 25, "provider_fetch_failed", "configuration changed", 0},
		{"server cooldown outlasts adapter timeout", []int{cooling, 200}, 2, "provider_response_saved", "", 90 * time.Second},
		{"server cooldown outlasts retry window", []int{cooling}, 2, "provider_fetch_failed", "retry window expired", time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db, registry, client := sharedDB, sharedRegistry, sharedClient
			if tt.retryAfter > 0 || tt.name == "timeout recovers" || slices.Contains(tt.statuses, pausedExpired) || slices.Contains(tt.statuses, configurationChanged) {
				db, registry, client = newProviderRetryStore(t, tt.retryAfter > 0)
			}
			repo := persistence.NewSetupManagerRepository(db)
			cache := persistence.NewProviderCacheRepository(db)
			mbid := uuid.NewString()
			valid := `{"id":"` + mbid + `","title":"Fixture Release","media":[]}`
			const secret = "untrusted upstream diagnostic"
			requests := 0
			wireAttempt := 0
			gateNow := time.Now()
			publicGate := musicbrainz.NewPublicRateGateWithWaiter(nil, func() time.Time { return gateNow })
			transport := lookupRetryTransport(func(req *http.Request) (*http.Response, error) {
				defer func() { requests++ }()
				if got := req.URL.Path; got != "/ws/2/release/"+mbid {
					t.Fatalf("unexpected request path: %s", got)
				}
				status, payload := http.StatusOK, valid // Seed the last-good cache.
				if wireAttempt < 0 {
					status, payload = http.StatusTooManyRequests, secret
				} else if requests != 0 {
					if wireAttempt >= len(tt.statuses) || tt.statuses[wireAttempt] < 0 {
						t.Fatalf("unexpected request at delivery %d", wireAttempt)
					}
					status = tt.statuses[wireAttempt]
					if status == 0 {
						return nil, fmt.Errorf("%s: %w", secret, context.DeadlineExceeded)
					}
					if status != http.StatusOK || tt.stage == "provider_fetch_failed" {
						payload = secret
					}
				}
				header := http.Header{"Content-Type": {"application/json"}}
				if status == http.StatusTooManyRequests && tt.retryAfter > 0 {
					header.Set("Retry-After", fmt.Sprint(int(tt.retryAfter.Seconds())))
				}
				return &http.Response{StatusCode: status,
					Header: header,
					Body:   io.NopCloser(strings.NewReader(payload)),
				}, nil
			})
			ops := service.NewOperationsWithRiver(repo, client)
			newFetch := func() *service.ProviderFetchService {
				return service.NewProviderFetchService(registry,
					service.NewProviderFactory(registry, publicGate, nil, &http.Client{Transport: transport}, nil), cache,
				).WithDurableOperations(repo, client)
			}
			fetch := newFetch()
			if _, err := fetch.LookupRelease(ctx, mbid); err != nil {
				t.Fatal(err)
			}
			op, err := fetch.StartProviderOperation(ctx, "release_lookup", mbid, 0, 0, true)
			if err != nil {
				t.Fatal(err)
			}
			lastGood, err := cache.GetCurrentCachedResponse(ctx, *op.ProviderSourceID, *op.ProviderCacheKey, *op.ProviderConfigurationIdentity)
			if err != nil || lastGood == nil || lastGood.FetchedAt == nil {
				t.Fatalf("seed last-good evidence: %+v, %v", lastGood, err)
			}
			parent := uuid.New()
			parentJob, err := client.Insert(ctx, persistence.MatchingEvaluationWakeArgs{OperationID: parent}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,river_job_id)
				VALUES (?, 'matching_evaluation_v1', 'queued', 'queued', '{}'::jsonb, ?)`, parent, parentJob.Job.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
				grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
				VALUES (?,?,?,?,'{}'::jsonb,0,0,?,?,'waiting_provider')`,
				parent, parent, parent.String(), make([]byte, 32), *op.ProviderSourceID, *op.ProviderConfigurationIdentity); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key)
				VALUES (?,?,?)`, parent, op.ID, *op.ProviderCacheKey); err != nil {
				t.Fatal(err)
			}
			if tt.name == "timeout recovers" {
				// Simulate a job claimed just before the catalog was disabled.
				if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 1, false); err != nil {
					t.Fatal(err)
				}
				err := NewProviderFetchWorker(newFetch(), ops).Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
					JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1, MaxAttempts: tt.maxAttempts},
					Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
				})
				var snooze *river.JobSnoozeError
				current := readScanDispatchOperation(t, ctx, repo, op.ID)
				if !errors.As(err, &snooze) || requests != 1 || current.State != "queued" || current.StartedAt == nil ||
					current.ProviderDeliveryClaimedAt != nil || current.RiverJobID == nil || *current.RiverJobID != *op.RiverJobID {
					t.Fatalf("disabled lookup: err=%v requests=%d operation=%+v", err, requests, current)
				}
				if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 1, true); err != nil {
					t.Fatal(err)
				}
			}
			wantRequests := 1 // Include the last-good seed.
			if tt.retryAfter > 0 {
				// An independent request sets the public cooldown before this job dispatches.
				gateNow = gateNow.Add(2 * time.Second)
				wireAttempt = -1
				provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{
					PublicGate: publicGate, HTTPClient: &http.Client{Transport: transport},
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = provider.LookupRelease(musicbrainz.WithDurableLookupRetries(ctx), mbid)
				if !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) || requests != 2 {
					t.Fatalf("seed public cooldown: requests=%d error=%v", requests, err)
				}
				wantRequests++
			}
			for i, status := range tt.statuses {
				wireAttempt = i
				if tt.name == "timeout recovers" && i == 1 {
					// Model a redelivery more than five minutes after the first
					// timeout, but still inside the ten-minute lookup window.
					if _, err := db.ExecContext(ctx, `UPDATE operation SET started_at=now()-interval '6 minutes' WHERE id=?`, op.ID); err != nil {
						t.Fatal(err)
					}
				}
				if status == pausedExpired {
					// Toggle through the same policy CAS as Settings. Neither the
					// durable attempt nor its successor's pending debit may reset.
					enable := func(enabled bool) {
						t.Helper()
						before, err := repo.ReadCatalogPolicies(ctx)
						if err != nil {
							t.Fatal(err)
						}
						var desired []persistence.CatalogPreference
						for _, policy := range before {
							if policy.Code == "musicbrainz" {
								policy.Enabled = enabled
							}
							desired = append(desired, persistence.CatalogPreference{Code: policy.Code, Enabled: policy.Enabled})
						}
						if err := repo.UpdateCatalogPolicies(ctx, before, desired); err != nil {
							t.Fatal(err)
						}
					}
					enable(false)
					paused := &river.Job[service.ProviderFetchOperationArgs]{
						JobRow: &rivertype.JobRow{ID: *op.RiverJobID, MaxAttempts: tt.maxAttempts},
						Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
					}
					err := runProviderDelivery(t, ctx, db, client, NewProviderFetchWorker(newFetch(), ops), paused)
					var snooze *river.JobSnoozeError
					current := readScanDispatchOperation(t, ctx, repo, op.ID)
					if !errors.As(err, &snooze) || requests != wantRequests || current.State != "queued" ||
						current.ProviderDeliveryClaimedAt != nil || current.RiverJobID == nil || *current.RiverJobID != paused.ID ||
						current.Attempt != op.Attempt || current.StartedAt == nil || op.StartedAt == nil || !current.StartedAt.Equal(*op.StartedAt) {
						t.Fatalf("pause changed lookup attempt: requests=%d error=%v", requests, err)
					}
					// Advance the stored start instead of sleeping during the pause.
					var expired time.Time
					if err := db.NewRaw(`UPDATE operation SET started_at=clock_timestamp()-interval '11 minutes'
						WHERE id=? RETURNING started_at`, op.ID).Scan(ctx, &expired); err != nil {
						t.Fatal(err)
					}
					enable(true)
					makeProviderDeliveryDue(t, ctx, db, paused.ID)
					op.StartedAt = &expired
				}
				if status == configurationChanged {
					if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://new-provider.invalid"); err != nil {
						t.Fatal(err)
					}
				}
				if status >= 0 {
					wantRequests++
				}
				// Recreate the service to discard all process-local state.
				worker := NewProviderFetchWorker(newFetch(), ops)
				job := &river.Job[service.ProviderFetchOperationArgs]{
					JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1, MaxAttempts: tt.maxAttempts},
					Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
				}
				err := runProviderDelivery(t, ctx, db, client, worker, job)
				current := readScanDispatchOperation(t, ctx, repo, op.ID)
				if status == pausedExpired {
					var preserved bool
					if err := db.NewRaw(`SELECT EXISTS (SELECT FROM provider_musicbrainz_delivery
						WHERE job_id=? AND state='pending' AND attempts=1)`, job.ID).Scan(ctx, &preserved); err != nil || !preserved ||
						current.StartedAt == nil || !current.StartedAt.Equal(*op.StartedAt) {
						t.Fatalf("expired lookup changed start or spent another attempt: %v", err)
					}
				}
				var outcome string
				var wakes int
				if err := db.NewRaw(`SELECT coalesce(terminal_outcome,'') FROM matching_provider_dependency
					WHERE parent_run_id=? AND request_id=?`, parent, op.ID).Scan(ctx, &outcome); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, parent).Scan(ctx, &wakes); err != nil {
					t.Fatal(err)
				}
				if requests != wantRequests || current.RiverJobID == nil || current.Attempt != op.Attempt {
					t.Fatalf("delivery changed across attempts: requests=%d op=%+v", requests, current)
				}
				if i < len(tt.statuses)-1 {
					if !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || strings.Contains(err.Error(), secret) ||
						current.State != "running" || current.SafeError != nil || current.ProviderDeliveryClaimedAt != nil ||
						*current.RiverJobID == job.ID || outcome != "" || wakes != 0 {
						t.Fatalf("handoff settled or leaked the operation: err=%v op=%+v outcome=%q wakes=%d", err, current, outcome, wakes)
					}
					var reason string
					var sends int
					var at time.Time
					if err := db.NewRaw(`SELECT d.reason,d.attempts,d.scheduled_at FROM provider_musicbrainz_delivery d
						JOIN river_job j ON (j.metadata->>'mb_successor')::bigint=d.job_id
						WHERE j.id=? AND d.job_id=? AND d.state='pending'`, job.ID, *current.RiverJobID).Scan(ctx, &reason, &sends, &at); err != nil {
						t.Fatal(err)
					}
					if status == cooling {
						if reason != "cooldown" || sends != 0 || time.Until(at) < time.Minute {
							t.Fatalf("wrong cooldown: %s %d %v", reason, sends, at)
						}
						gateNow = gateNow.Add(tt.retryAfter)
					} else if reason != "http_deadline" || sends != i+1 {
						t.Fatalf("wrong transport retry: %s %d", reason, sends)
					}
					// Simulate lost ACK after the handoff transaction committed.
					if err := worker.Work(ctx, job); err != nil || requests != wantRequests {
						t.Fatalf("old delivery repeated HTTP: requests=%d err=%v", requests, err)
					}
					op = current
					makeProviderDeliveryDue(t, ctx, db, *op.RiverJobID)
					continue
				}
				if *current.RiverJobID != job.ID {
					t.Fatal("terminal delivery scheduled another request")
				}
				wantState := "succeeded"
				if tt.safeReason != "" {
					wantState = "failed"
					if current.SafeError == nil || !strings.Contains(*current.SafeError, tt.safeReason) || strings.Contains(*current.SafeError, secret) {
						t.Fatalf("bad terminal diagnostic: %+v", current)
					}
					if strings.Contains(*current.SafeError, "Retry limit reached") != (status == 0) {
						t.Fatalf("incorrect exhaustion diagnostic: %s", *current.SafeError)
					}
				}
				if err != nil || current.State != wantState || current.Stage != tt.stage || outcome != wantState || wakes != 1 {
					t.Fatalf("unexpected settlement: err=%v op=%+v outcome=%q wakes=%d", err, current, outcome, wakes)
				}
			}
			checkTime := tt.safeReason != ""
			var preserved bool
			if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_response_cache
				WHERE provider_source_id=? AND cache_key=? AND payload=?::jsonb AND (NOT ? OR fetched_at=?))`,
				*op.ProviderSourceID, *op.ProviderCacheKey, string(lastGood.Payload), checkTime, *lastGood.FetchedAt,
			).Scan(ctx, &preserved); err != nil || !preserved {
				t.Fatalf("last-good evidence was lost: %v", err)
			}
		})
	}
}
