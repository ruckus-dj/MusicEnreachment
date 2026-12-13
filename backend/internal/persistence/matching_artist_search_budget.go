package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const MandatoryArtistSearchMaxAttempts = 3

var (
	ErrMandatoryArtistSearchTooEarly        = errors.New("mandatory artist search retry is not due")
	ErrMandatoryArtistSearchExhausted       = errors.New("mandatory artist search attempt budget exhausted")
	ErrMandatoryArtistSearchAlreadyReserved = errors.New("mandatory artist search attempt already reserved for this execution")
	ErrMandatoryArtistSearchExpired         = errors.New("mandatory artist search execution claim expired")
	ErrMandatoryArtistSearchStale           = errors.New("mandatory artist search execution is stale")
)

// MandatoryArtistSearchBudget is the durable upstream request budget of an
// automatic matching run's initial artist search.
type MandatoryArtistSearchBudget struct {
	Attempts int
	RetryAt  *time.Time
}

// ReadMandatoryArtistSearchBudget returns nil only for unrelated provider work.
// An owned operation that has lost its matching authority returns a stale error.
func (repository *ProviderCacheRepository) ReadMandatoryArtistSearchBudget(ctx context.Context, fence ProviderDeliveryFence) (*MandatoryArtistSearchBudget, error) {
	var budget *MandatoryArtistSearchBudget
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, err := lockMandatoryArtistSearchBudget(ctx, tx, fence)
		if err == nil && row != nil {
			budget = &row.MandatoryArtistSearchBudget
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return budget, nil
}

// ReserveMandatoryArtistSearchAttempt charges the exact execution immediately
// before its upstream request. The transaction ends before the caller can send.
func (repository *ProviderCacheRepository) ReserveMandatoryArtistSearchAttempt(ctx context.Context, fence ProviderDeliveryFence) (int, error) {
	var attempts int
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, err := lockMandatoryArtistSearchBudget(ctx, tx, fence)
		if err != nil {
			return err
		}
		switch {
		case row == nil:
			return ErrMandatoryArtistSearchStale
		case row.LastChargedEpoch.Int64 == fence.ExecutionEpoch:
			return ErrMandatoryArtistSearchAlreadyReserved
		case row.Attempts >= MandatoryArtistSearchMaxAttempts:
			return ErrMandatoryArtistSearchExhausted
		case row.RetryAt != nil && row.RetryAt.After(row.Now):
			return ErrMandatoryArtistSearchTooEarly
		}
		if err := tx.NewRaw(`UPDATE operation SET mandatory_artist_search_attempts=mandatory_artist_search_attempts+1,
			mandatory_artist_search_last_charged_epoch=?, updated_at=clock_timestamp()
			WHERE id=? AND provider_delivery_claimed_at >= clock_timestamp() - interval '5 minutes'
			RETURNING mandatory_artist_search_attempts`, fence.ExecutionEpoch, fence.OperationID).Scan(ctx, &attempts); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrMandatoryArtistSearchExpired
			}
			return fmt.Errorf("reserve mandatory artist search attempt: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return attempts, nil
}

// DeferMandatoryArtistSearch stores a monotonic deadline and releases the exact
// claim for a River snooze without completing any matching dependency. This
// also covers a provider cooldown that prevented a reservation in this epoch.
func (repository *ProviderCacheRepository) DeferMandatoryArtistSearch(ctx context.Context, fence ProviderDeliveryFence, attempts int, retryAt time.Time) (bool, error) {
	if attempts < 0 || attempts > MandatoryArtistSearchMaxAttempts || retryAt.IsZero() {
		return false, errors.New("defer mandatory artist search: invalid attempt count or retry time")
	}
	var released bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, err := lockMandatoryArtistSearchBudget(ctx, tx, fence)
		if err != nil || row == nil || row.Attempts != attempts {
			return err
		}
		var epoch int64
		if err := tx.NewRaw(`UPDATE operation SET mandatory_artist_search_retry_at=GREATEST(mandatory_artist_search_retry_at, ?::timestamptz),
			provider_delivery_claimed_at=NULL, provider_execution_epoch=provider_execution_epoch+1, updated_at=clock_timestamp()
			WHERE id=? AND provider_delivery_claimed_at >= clock_timestamp() - interval '5 minutes'
			RETURNING provider_execution_epoch`, retryAt, fence.OperationID).Scan(ctx, &epoch); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrMandatoryArtistSearchExpired
			}
			return fmt.Errorf("defer mandatory artist search: %w", err)
		}
		released = true
		return nil
	})
	return released && err == nil, err
}

type mandatoryArtistSearchBudgetRow struct {
	MandatoryArtistSearchBudget
	LastChargedEpoch sql.NullInt64
	ClaimedAt        *time.Time
	CurrentDelivery  bool
	Now              time.Time
}

func lockMandatoryArtistSearchBudget(ctx context.Context, tx bun.Tx, fence ProviderDeliveryFence) (*mandatoryArtistSearchBudgetRow, error) {
	if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
		return nil, ErrMandatoryArtistSearchStale
	}
	// Match provider settlement and discovery's configuration -> operation
	// lock order. Ordinary operation transitions cannot reset these columns.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
		return nil, fmt.Errorf("lock mandatory artist search configuration: %w", err)
	}
	var row mandatoryArtistSearchBudgetRow
	var mandatory bool
	var sourceID *uuid.UUID
	var configIdentity *string
	err := tx.NewRaw(`SELECT mandatory_artist_search, mandatory_artist_search_attempts, mandatory_artist_search_retry_at,
		mandatory_artist_search_last_charged_epoch, provider_delivery_claimed_at, provider_source_id, provider_configuration_identity,
		(state IN ('queued','running') AND attempt=? AND river_job_id=? AND provider_execution_epoch=?) IS TRUE
		FROM operation WHERE id=? FOR UPDATE`,
		fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, fence.OperationID).
		Scan(ctx, &mandatory, &row.Attempts, &row.RetryAt, &row.LastChargedEpoch, &row.ClaimedAt, &sourceID, &configIdentity, &row.CurrentDelivery)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMandatoryArtistSearchStale
	}
	if err != nil {
		return nil, fmt.Errorf("lock mandatory artist search operation: %w", err)
	}
	if !mandatory {
		return nil, nil
	}
	if !row.CurrentDelivery || row.ClaimedAt == nil {
		return nil, ErrMandatoryArtistSearchStale
	}

	// The initial request ID in the frozen intent determines ownership. A
	// matching key (or even an extra dependency row for that key) isn't enough.
	var expectations []bool
	if err := tx.NewRaw(`SELECT (dependency.terminal_outcome IS NULL
		AND dependency.cache_key=child.provider_cache_key
		AND initial.input->>'kind'=child.kind AND initial.input->>'cache_key'=dependency.cache_key
		AND initial.input->'input'=child.input_snapshot
		AND acquisition.intent->'query_descriptor'=child.input_snapshot
		AND run.immutable_plan->'query_descriptor'=child.input_snapshot
		AND run.provider_source_id=child.provider_source_id
		AND run.provider_configuration_identity=child.provider_configuration_identity
		AND run.quiesced_at IS NULL AND run.state IN ('queued','running','waiting_provider')) IS TRUE
		FROM matching_run run
		JOIN matching_provider_dependency dependency ON dependency.parent_run_id=run.id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
		JOIN operation child ON child.id=dependency.request_id
		CROSS JOIN LATERAL (SELECT acquisition.intent->'initial_provider_inputs'->0 AS input) initial
		WHERE dependency.request_id=? AND initial.input->>'operation_id'=child.id::text
		AND run.immutable_plan->>'intent'='automatic_artist_acquisition'
		AND run.immutable_plan->>'mode'='automatic'
		ORDER BY run.id FOR SHARE OF run, dependency`, fence.OperationID).Scan(ctx, &expectations); err != nil {
		return nil, fmt.Errorf("lock mandatory artist search dependency: %w", err)
	}
	if len(expectations) != 1 || !expectations[0] {
		return nil, ErrMandatoryArtistSearchStale
	}

	source, err := readCurrentArtistSource(ctx, tx, true)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return nil, ErrMandatoryArtistSearchStale
	}
	if err != nil {
		return nil, fmt.Errorf("lock mandatory artist search source: %w", err)
	}
	if sourceID == nil || *sourceID != source.ID || configIdentity == nil || *configIdentity != source.ConfigurationIdentity {
		return nil, ErrMandatoryArtistSearchStale
	}
	if err := tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &row.Now); err != nil {
		return nil, fmt.Errorf("read mandatory artist search clock: %w", err)
	}
	if row.ClaimedAt.Before(row.Now.Add(-5 * time.Minute)) {
		return nil, ErrMandatoryArtistSearchExpired
	}
	return &row, nil
}
