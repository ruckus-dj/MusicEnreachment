//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

func TestMandatoryArtistSearchRetriesParentDispatchPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"claim", "reserve", "capture", "settle", "authority ABA", "authority ABA between attempts"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			run := prepareMandatoryArtistSearchBudget(t)
			run.exec(t, `UPDATE river_job SET state='running', attempt=1 WHERE id=?`, run.jobID)
			switch step {
			case "claim":
				run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=NULL WHERE id=?`, run.fence.OperationID)
			case "capture":
				if got, err := run.cache.ReserveMandatoryArtistSearchAttempt(run.ctx, run.fence); got != 1 || err != nil {
					t.Fatalf("reserve before capture: %d, %v", got, err)
				}
			case "settle":
				captureMandatoryEmptySearchForRecovery(t, run, 1)
			}

			// Run real parent dispatch after observing the search revision,
			// before the child can lock any of the rows it will write. For
			// settlement, race the parent state used by wake registration too.
			barrier := "SELECT operation_id FROM matching_run"
			if step == "settle" {
				barrier = "UPDATE operation SET state='succeeded'"
			}
			parent := run.admission.OriginalRunID
			authorityABA := func(ctx context.Context) {
				for _, increment := range []int{1, -1} {
					err := run.repository.TransitionOperation(ctx, parent, func(operation *persistence.Operation) error {
						operation.Attempt += increment
						return nil
					})
					if err != nil {
						t.Fatalf("intervening parent attempt change: %v", err)
					}
				}
			}
			hook := mandatorySearchDispatchBarrier{query: barrier, intervene: func(ctx context.Context) {
				if _, outcome, err := run.repository.ClaimMatchingDelivery(ctx, parent, 1, run.jobID, 1); err != nil ||
					outcome != persistence.MatchingDeliveryClaimed {
					t.Fatalf("intervening parent claim: %v, %v", outcome, err)
				}
				if step == "authority ABA" {
					authorityABA(ctx)
				}
			}}
			if step == "authority ABA between attempts" {
				hook.beforeRetry = authorityABA
			}
			cache := persistence.NewProviderCacheRepository(run.db.WithQueryHook(&hook))
			switch step {
			case "claim":
				got, _, err := cache.ClaimMandatoryArtistSearchDelivery(run.ctx, run.fence.OperationID, run.fence.Attempt, run.fence.RiverJobID)
				if got.ExecutionEpoch != run.fence.ExecutionEpoch+1 || err != nil {
					t.Fatalf("claim: %+v, %v", got, err)
				}
				assertMandatoryArtistSearchBudget(t, run, got, 0, nil)
			case "reserve":
				if got, err := cache.ReserveMandatoryArtistSearchAttempt(run.ctx, run.fence); got != 1 || err != nil {
					t.Fatalf("reserve once: %d, %v", got, err)
				}
				assertMandatoryArtistSearchBudget(t, run, run.fence, 1, nil)
			case "authority ABA", "authority ABA between attempts":
				if got, err := cache.ReserveMandatoryArtistSearchAttempt(run.ctx, run.fence); got != 0 ||
					!errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
					t.Fatalf("reserve after authority ABA: %d, %v", got, err)
				}
				assertMandatoryArtistSearchBudget(t, run, run.fence, 0, nil)
			case "capture":
				if err := cache.ApplySuccessfulDiscovery(run.ctx, persistence.ProviderSuccessfulResponse{
					Ticket: persistence.ProviderRefreshTicket{
						ProviderSourceID: *run.operation.ProviderSourceID, ProviderID: *run.operation.ProviderID,
						CacheKey: *run.operation.ProviderCacheKey, ConfigurationIdentity: *run.operation.ProviderConfigurationIdentity,
					},
					FetchedAt: time.Now().UTC(), Delivery: &run.fence,
					Payload: json.RawMessage(`{"created":"2026-01-02T03:04:05Z","count":0,"offset":0,"artists":[]}`),
				}); err != nil {
					t.Fatalf("capture: %v", err)
				}
				var receipts int
				var resultRevision int64
				if err := run.db.NewRaw(`SELECT count(accepted_artist_response),
					(SELECT provider_result_revision FROM operation WHERE id=?)
					FROM matching_provider_dependency WHERE request_id=?`, run.fence.OperationID, run.fence.OperationID).
					Scan(run.ctx, &receipts, &resultRevision); err != nil || receipts != 1 || resultRevision != 1 {
					t.Fatalf("capture reconciliation: receipts=%d result revision=%d err=%v", receipts, resultRevision, err)
				}
				assertMandatoryArtistSearchBudget(t, run, run.fence, 1, nil)
			case "settle":
				if changed, err := cache.SettleAcceptedMandatoryArtistSearch(run.ctx, run.fence, run.client, "provider_response_saved"); !changed || err != nil {
					t.Fatalf("settle: %v, %v", changed, err)
				}
				assertMandatoryArtistSearchRecovery(t, run, "succeeded", "succeeded", 1, 1)
			}
			wantObservations := 2
			if step == "authority ABA" {
				wantObservations = 1
			}
			if hook.observations != wantObservations || hook.intervene != nil {
				t.Fatalf("scope observations=%d, want %d; barrier run=%v", hook.observations, wantObservations, hook.intervene == nil)
			}
		})
	}
}

func TestMandatoryArtistSearchClaimDuringCurrentRequestReconciliationPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"acknowledgment", "displacement", "displacement ABA"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			run := prepareMandatoryArtistSearchBudget(t)
			ctx, cancel := context.WithTimeout(run.ctx, 10*time.Second)
			defer cancel()
			groupID := run.source.group.ID
			inventory := persistence.NewSourceInventoryRepository(run.db)
			var requested, reconciled int64
			if err := run.db.NewRaw(`SELECT requested_generation,reconciled_generation
				FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &requested, &reconciled); err != nil {
				t.Fatal(err)
			}
			if requested <= reconciled {
				t.Fatalf("fixture has no pending acknowledgment: requested=%d reconciled=%d", requested, reconciled)
			}
			run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=NULL WHERE id=?`, run.fence.OperationID)

			// Commit the reconciliation change after the child has observed the
			// revision, but before its provisional claim and final confirmation.
			hook := mandatorySearchDispatchBarrier{query: "UPDATE operation SET state='running', stage='fetching_provider'",
				intervene: func(ctx context.Context) {
					if err := run.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						if change == "acknowledgment" {
							return inventory.AcknowledgeCurrentRequestWith(ctx, tx, groupID, requested)
						}
						return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{groupID})
					}); err != nil {
						t.Fatalf("intervening reconciliation: %v", err)
					}
					if change == "displacement ABA" {
						// Restore the old generation after the real request
						// commits, without undoing that writer's hard revision.
						if _, err := run.db.NewRaw(`UPDATE incoming_matching_generation SET requested_generation=? WHERE group_id=?`,
							requested, groupID).Exec(ctx); err != nil {
							t.Fatalf("restore requested generation: %v", err)
						}
					}
				}}
			cache := persistence.NewProviderCacheRepository(run.db.WithQueryHook(&hook))
			got, _, err := cache.ClaimMandatoryArtistSearchDelivery(ctx, run.fence.OperationID, run.fence.Attempt, run.fence.RiverJobID)
			if hook.intervene != nil || hook.observations != 1 {
				t.Fatalf("claim interleaving: ran=%v observations=%d", hook.intervene == nil, hook.observations)
			}
			wantEpoch := run.fence.ExecutionEpoch
			switch change {
			case "acknowledgment":
				wantEpoch++
				wantFence := run.fence
				wantFence.ExecutionEpoch = wantEpoch
				if err != nil || got != wantFence {
					t.Fatalf("claim after acknowledgment: %+v, %v; want %+v", got, err, wantFence)
				}
				reconciled = requested
			default:
				if !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) || got != (persistence.ProviderDeliveryFence{}) {
					t.Fatalf("claim after %s: %+v, %v; want stale and no fence", change, got, err)
				}
				if change == "displacement" {
					requested++
				}
			}
			var intact bool
			if err := run.db.NewRaw(`SELECT op.provider_execution_epoch=? AND (op.provider_delivery_claimed_at IS NOT NULL)=?
				AND op.mandatory_artist_search_attempts=0 AND op.mandatory_artist_search_last_charged_epoch IS NULL
				AND generation.requested_generation=? AND generation.reconciled_generation=?
				FROM operation op CROSS JOIN incoming_matching_generation generation WHERE op.id=? AND generation.group_id=?`,
				wantEpoch, change == "acknowledgment", requested, reconciled, run.fence.OperationID, groupID).Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("committed claim, budget or generation mismatch: intact=%v err=%v", intact, err)
			}
		})
	}
}

type mandatorySearchDispatchBarrier struct {
	query        string
	observations int
	intervene    func(context.Context)
	beforeRetry  func(context.Context)
}

func (hook *mandatorySearchDispatchBarrier) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if strings.Contains(event.Query, "SELECT revision, revision-delivery_bumps") {
		hook.observations++
		if hook.observations == 2 && hook.beforeRetry != nil {
			hook.beforeRetry(ctx)
		}
	}
	if hook.intervene != nil && strings.Contains(event.Query, hook.query) {
		intervene := hook.intervene
		hook.intervene = nil
		intervene(ctx)
	}
	return ctx
}

func (*mandatorySearchDispatchBarrier) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestSettleAcceptedMandatoryArtistSearchRetriesConfirmedRollbackPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	captureMandatoryEmptySearchForRecovery(t, run, 1)
	client := &mandatorySearchDeadlockOnce{RiverInserter: run.client}
	if changed, err := run.cache.SettleAcceptedMandatoryArtistSearch(run.ctx, run.fence, client, "provider_response_saved"); !changed || err != nil {
		t.Fatalf("settle after confirmed rollback: %v, %v", changed, err)
	}
	if client.calls != 2 {
		t.Fatalf("wake write attempts=%d, want 2", client.calls)
	}
	assertMandatoryArtistSearchRecovery(t, run, "succeeded", "succeeded", 1, 1)
}

type mandatorySearchDeadlockOnce struct {
	persistence.RiverInserter
	calls int
}

func (client *mandatorySearchDeadlockOnce) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	result, err := client.RiverInserter.InsertTx(ctx, tx, args, opts)
	client.calls++
	if client.calls == 1 && err == nil {
		// Fail after the provisional wake exists. The retry must not leave
		// that wake, or its child/edge changes, committed alongside the winner.
		return nil, &pgconn.PgError{Code: "40P01", Message: "forced deadlock"}
	}
	return result, err
}
