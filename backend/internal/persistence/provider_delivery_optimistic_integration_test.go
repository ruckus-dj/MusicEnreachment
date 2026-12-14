//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

// Run the competing writer after the authority and cache-generation reads,
// while the acceptance transaction is still open and before its cache DML.
type deliveryOptimisticHook struct {
	reserve  func()
	compete  func(context.Context)
	db       *bun.DB
	fence    persistence.ProviderDeliveryFence
	rollback bool
	reads    int
	released bool
	err      error
}

func (*deliveryOptimisticHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *deliveryOptimisticHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if h.compete != nil && event.Err == nil && strings.Contains(event.Query, "input_snapshot::text,provider_result_revision") {
		run := h.compete
		h.compete = nil
		run(ctx)
		return
	}
	if event.Err != nil || !strings.Contains(event.Query, "SELECT generation, fetch_order, accepted_generation") ||
		!strings.Contains(event.Query, "provider_response_cache") {
		return
	}
	h.reads++
	if h.reads != 1 {
		return
	}
	if h.reserve != nil {
		h.reserve()
		return
	}
	if h.db == nil {
		return
	}
	writer, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !h.rollback {
		h.released, h.err = persistence.NewProviderCacheRepository(h.db).ReleaseMusicBrainzLookupDeliveryForRetry(writer, h.fence)
		return
	}
	tx, err := h.db.BeginTx(writer, nil)
	if err != nil {
		h.err = err
		return
	}
	defer tx.Rollback()
	// The public repository constructor accepts only *bun.DB. Execute the
	// same fenced update in a transaction to exercise a rolled-back writer.
	result, err := tx.ExecContext(writer, `UPDATE operation
		SET provider_delivery_claimed_at=NULL, provider_execution_epoch=provider_execution_epoch+1
		WHERE id=? AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND kind IN ('provider_artist_lookup','provider_release_lookup','provider_recording_lookup')
		AND state='running' AND provider_delivery_claimed_at IS NOT NULL`,
		h.fence.OperationID, h.fence.Attempt, h.fence.RiverJobID, h.fence.ExecutionEpoch)
	if err != nil {
		h.err = err
		return
	}
	rows, err := result.RowsAffected()
	h.released, h.err = rows == 1, err
}

func TestProviderDeliveryOptimisticConcurrentRelease(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			t.Parallel()
			f := newM014Fixture(t)
			ctx := t.Context()
			ticket := f.reserve(t)
			sourceID, identity, key := f.source.ID, ticket.ConfigurationIdentity, ticket.CacheKey
			jobID := int64(918)
			operation := &persistence.Operation{
				ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued",
				InputSnapshot:    json.RawMessage(`{"schema_version":1,"mbid":"10000000-0000-4000-8000-000000000001"}`),
				ProviderSourceID: &sourceID, ProviderConfigurationIdentity: &identity, ProviderCacheKey: &key,
				RiverJobID: &jobID,
			}
			operations := persistence.NewSetupManagerRepository(f.db)
			if err := operations.CreateOperation(ctx, operation); err != nil {
				t.Fatal(err)
			}
			epoch, claimed, err := operations.ClaimProviderOperationDelivery(ctx, operation.ID, 1, jobID)
			if err != nil || !claimed {
				t.Fatalf("claim delivery: epoch=%d claimed=%t err=%v", epoch, claimed, err)
			}
			if _, err := f.db.ExecContext(ctx, `UPDATE operation SET state='running' WHERE id=?`, operation.ID); err != nil {
				t.Fatal(err)
			}
			fence := persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: 1, RiverJobID: jobID, ExecutionEpoch: epoch}
			response := m014Response(t, ticket, "accepted", time.Now().UTC())
			response.Delivery = &fence
			before := f.snapshot(t)
			hook := &deliveryOptimisticHook{db: f.db, fence: fence, rollback: rollback}
			accepted, err := persistence.NewProviderCacheRepository(f.db.WithQueryHook(hook)).ApplySuccessfulResponseWithAcceptedPayload(ctx, response)
			if hook.reads != 1 || hook.err != nil || !hook.released {
				t.Fatalf("independent release while acceptance open: reads=%d released=%t err=%v; acceptance err=%v", hook.reads, hook.released, hook.err, err)
			}
			if rollback {
				if err != nil || len(accepted) == 0 {
					t.Fatalf("rolled-back release rejected acceptance: payload=%s err=%v", accepted, err)
				}
				f.assertAccepted(t, ticket, "accepted", response.FetchedAt)
				// Observe the next delivery result before a competing acceptance,
				// but reach the cache only after that identical result commits.
				ticket = f.reserve(t)
				response = m014Response(t, ticket, "accepted", response.FetchedAt.Add(time.Minute))
				response.Delivery = &fence
				race := &deliveryOptimisticHook{compete: func(ctx context.Context) {
					writer, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					if err := persistence.NewProviderCacheRepository(f.db).ApplySuccessfulResponse(writer, response); err != nil {
						t.Fatalf("concurrent delivery: %v", err)
					}
				}}
				accepted, err = persistence.NewProviderCacheRepository(f.db.WithQueryHook(race)).ApplySuccessfulResponseWithAcceptedPayload(ctx, response)
				if err != nil || race.compete != nil {
					t.Fatalf("identical concurrent delivery: %v", err)
				}
				var matches bool
				if err := f.db.NewRaw(`SELECT provider_result_epoch=? AND provider_result_order=?
					AND provider_result_generation=? AND provider_result_revision=2 AND provider_result_kind='response'
					AND provider_result_digest=sha256(convert_to(?::jsonb::text,'UTF8'))
					FROM operation WHERE id=?`, epoch, ticket.FetchOrder, ticket.Generation, string(accepted), operation.ID).
					Scan(ctx, &matches); err != nil || !matches {
					t.Fatalf("delivery receipt matches=%t err=%v", matches, err)
				}
				stale := &deliveryOptimisticHook{reserve: func() {
					writer, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					// Exercise the reservation write without BeginRefresh's
					// separate graph guard serializing the race first.
					if _, err := f.db.ExecContext(writer, `UPDATE provider_response_cache
						SET generation=generation+1,fetch_order=nextval('provider_fetch_order_seq')
						WHERE provider_source_id=? AND cache_key=?`, sourceID, key); err != nil {
						t.Fatalf("supersede replay: %v", err)
					}
				}}
				err = persistence.NewProviderCacheRepository(f.db.WithQueryHook(stale)).ApplySuccessfulResponse(ctx, response)
				if err == nil || stale.reads != 1 {
					t.Fatalf("superseded replay: reads=%d err=%v", stale.reads, err)
				}
				var replays int
				if err := f.db.NewRaw(`SELECT delivery_replay_count FROM provider_response_cache
					WHERE provider_source_id=? AND cache_key=?`, sourceID, key).Scan(ctx, &replays); err != nil || replays != 1 {
					t.Fatalf("committed delivery replays=%d err=%v", replays, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("stale delivery accepted: payload=%s", accepted)
			}
			if after := f.snapshot(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("stale delivery changed cache or graph:\nbefore=%v\nafter=%v", before, after)
			}
		})
	}
}
