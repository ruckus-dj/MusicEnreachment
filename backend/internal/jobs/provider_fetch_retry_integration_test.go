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

func TestProviderFetchLookupRetryPostgreSQL(t *testing.T) {
	// Negative statuses model deliveries that do not contact the provider.
	const (
		configurationChanged = -1
		cooling              = -2
		retryWindowExpired   = -3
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
		{"timeouts exhaust application budget", []int{0, 0, 0}, 25, persistence.MusicBrainzUnavailableStage, "timed out", 0},
		{"timeouts exhaust smaller River budget", []int{0, 0}, 2, persistence.MusicBrainzUnavailableStage, "timed out", 0},
		{"server error is terminal", []int{503}, 25, persistence.MusicBrainzUnavailableStage, "HTTP 503", 0},
		{"rate limit is terminal", []int{429}, 2, persistence.MusicBrainzUnavailableStage, "HTTP 429", 0},
		{"not found is terminal", []int{404}, 25, "provider_entity_not_found", "no longer returns", 0},
		{"invalid payload is terminal", []int{http.StatusOK}, 25, "provider_fetch_failed", "invalid response", 0},
		{"configuration change fences retry", []int{0, configurationChanged}, 25, "provider_fetch_failed", "configuration changed", 0},
		{"server cooldown outlasts adapter timeout", []int{cooling, 200}, 2, "provider_response_saved", "", 90 * time.Second},
		{"server cooldown outlasts retry window", []int{cooling, retryWindowExpired}, 2, "provider_fetch_failed", "retry window expired", time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db, registry, client := sharedDB, sharedRegistry, sharedClient
			if tt.retryAfter > 0 || tt.name == "timeout recovers" || slices.Contains(tt.statuses, configurationChanged) {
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
				if !errors.As(err, &snooze) || requests != 1 || current.State != "queued" || current.StartedAt != nil ||
					current.ProviderDeliveryClaimedAt != nil || current.RiverJobID == nil || *current.RiverJobID != *op.RiverJobID {
					t.Fatalf("disabled lookup: err=%v requests=%d operation=%+v", err, requests, current)
				}
				if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 1, true); err != nil {
					t.Fatal(err)
				}
			}
			attempt, wantRequests := 1, 1 // Include the last-good seed.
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
				if status == configurationChanged {
					if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://new-provider.invalid"); err != nil {
						t.Fatal(err)
					}
				}
				if status == retryWindowExpired {
					if _, err := db.ExecContext(ctx, `UPDATE operation SET started_at=now()-interval '10 minutes' WHERE id=?`, op.ID); err != nil {
						t.Fatal(err)
					}
				}
				if status >= 0 {
					wantRequests++
				}
				// Recreate the process-local gate rather than sleeping through
				// the cooldown. Every redelivery uses the original River job ID.
				worker := NewProviderFetchWorker(newFetch(), ops)
				err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
					JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: attempt, MaxAttempts: tt.maxAttempts},
					Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
				})
				current := readScanDispatchOperation(t, ctx, repo, op.ID)
				var outcome string
				var wakes int
				if err := db.NewRaw(`SELECT coalesce(terminal_outcome,'') FROM matching_provider_dependency
					WHERE parent_run_id=? AND request_id=?`, parent, op.ID).Scan(ctx, &outcome); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, parent).Scan(ctx, &wakes); err != nil {
					t.Fatal(err)
				}
				if requests != wantRequests || current.RiverJobID == nil || *current.RiverJobID != *op.RiverJobID || current.Attempt != op.Attempt {
					t.Fatalf("delivery changed across attempts: requests=%d op=%+v", requests, current)
				}
				if i < len(tt.statuses)-1 {
					var snooze *river.JobSnoozeError
					isSnooze := errors.As(err, &snooze)
					if err == nil || isSnooze != (status == cooling) || strings.Contains(err.Error(), secret) ||
						current.State != "running" || current.SafeError != nil || current.ProviderDeliveryClaimedAt != nil ||
						outcome != "" || wakes != 0 {
						t.Fatalf("retry settled or leaked the operation: err=%v op=%+v outcome=%q wakes=%d", err, current, outcome, wakes)
					}
					wantReason, wantHTTP := "http_status", status
					switch status {
					case 0:
						wantReason, wantHTTP = "http_deadline", 0
					case cooling:
						wantReason, wantHTTP = "provider_cooldown", 0
					}
					if reason, httpStatus := service.ProviderRetryDiagnostic(err); reason != wantReason || httpStatus != wantHTTP {
						t.Fatalf("provider retry diagnostic = %q, HTTP %d; want %q, HTTP %d", reason, httpStatus, wantReason, wantHTTP)
					}
					facts, safeErr := safeDeliveryError(ctx, err)
					if facts.Reason != wantReason || safeErr == nil ||
						strings.Contains(safeErr.Error(), secret) || errors.As(safeErr, &snooze) != isSnooze {
						t.Fatalf("River retry diagnostic = %q, %v; want %q (snooze=%v)", facts.Reason, safeErr, wantReason, isSnooze)
					}
					if isSnooze {
						if facts.DurationMS != nil || facts.DurationBasis != "" {
							t.Fatalf("pre-wire lookup deferral retained an exchange duration: %+v", facts)
						}
					} else if facts.DurationMS == nil || facts.DurationBasis != deliverydiagnostic.DurationBasisHTTPExchange {
						t.Fatalf("lookup retry did not retain the measured exchange: %+v", facts)
					}
					if isSnooze {
						if snooze.Duration <= musicbrainz.RequestTimeout ||
							(tt.retryAfter == time.Hour && (snooze.Duration <= 9*time.Minute || snooze.Duration > 10*time.Minute)) ||
							(tt.retryAfter != time.Hour && snooze.Duration != tt.retryAfter) {
							t.Fatalf("incorrect cooldown snooze: %s", snooze.Duration)
						}
						gateNow = gateNow.Add(snooze.Duration)
					} else {
						attempt++
					}
					continue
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
