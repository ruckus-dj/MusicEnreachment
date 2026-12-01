package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// MatchingLocalRecheckFetchJobKind is the provider-queue retrieval half of one
// Local matching recheck. It performs only MusicBrainz retrieval and hands the
// compact accepted evidence back to MatchingLocalRecheckSettlementJobKind.
const MatchingLocalRecheckFetchJobKind = "matching_local_recheck_fetch_v1"

// MatchingLocalRecheckSettlementJobKind resumes scoring and settlement on the
// matching-local-recheck queue after the provider retrieval is durable.
const MatchingLocalRecheckSettlementJobKind = "matching_local_recheck_settlement_v1"

// errMatchingLocalRecheckHandoffStale means the obligation moved, settled, or
// the captured provider source/configuration no longer matches. A stale handoff
// is a no-op, not a failure: the next dispatch observes the new due version.
var errMatchingLocalRecheckHandoffStale = errors.New("local matching recheck handoff is stale")

var matchingLocalRecheckActiveJobStates = []string{"available", "pending", "running", "retryable", "scheduled"}

// ReadMatchingLocalRecheckHandoffTarget loads one obligation only while its
// exact due version and captured provider source are still current. It is used
// by both provider retrieval and settlement workers; a changed configuration
// fails closed instead of continuing against another endpoint.
func (repository *IncomingMatchCandidateRepository) ReadMatchingLocalRecheckHandoffTarget(
	ctx context.Context, id uuid.UUID, due time.Time, source AutomaticFallbackProviderSource,
) (*MatchingLocalRecheckTarget, bool, error) {
	var target *MatchingLocalRecheckTarget
	found := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		found, err = matchingLocalRecheckHandoffCurrentTx(ctx, tx, id, due, source, false)
		if err != nil || !found {
			return err
		}
		target, _, err = readMatchingLocalRecheckTarget(ctx, tx, id, false)
		if err != nil {
			return err
		}
		found = target != nil
		if found {
			target.ProviderConfigurationIdentity = source.ConfigurationIdentity
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return target, found, nil
}

// MatchingLocalRecheckSettlementPending reports whether a continuation for the
// exact obligation is already durable. A retrieval replay must not enqueue a
// second continuation, and the dispatch tick must not start a second fetch.
func (repository *IncomingMatchCandidateRepository) MatchingLocalRecheckSettlementPending(
	ctx context.Context, id uuid.UUID, due time.Time, configurationIdentity string,
) (bool, error) {
	var pending bool
	err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM river_job
		WHERE state IN (?) AND kind=? AND (args->>'recheck_id')::uuid=?
			AND (args->>'due')::timestamptz=? AND args->>'configuration_identity'=?
	)`, bun.List(matchingLocalRecheckActiveJobStates), MatchingLocalRecheckSettlementJobKind,
		id, due, configurationIdentity).Scan(ctx, &pending)
	return pending, err
}

// EnqueueMatchingLocalRecheckRetrieval atomically fences one due obligation to
// one provider retrieval. The row lock, the due version, the captured
// source/configuration, and River uniqueness all agree before the job exists.
func (repository *IncomingMatchCandidateRepository) EnqueueMatchingLocalRecheckRetrieval(
	ctx context.Context, expected MatchingLocalRecheckTarget, source AutomaticFallbackProviderSource,
	client RiverInserter, args river.JobArgs, options *river.InsertOpts,
) (bool, error) {
	return repository.enqueueMatchingLocalRecheckHandoff(ctx, expected, source, client, args, options, true)
}

// EnqueueMatchingLocalRecheckSettlement atomically hands a completed retrieval
// to the matching-local-recheck queue. It never reopens a moved obligation and
// deduplicates an exact replay of the same due version and configuration.
func (repository *IncomingMatchCandidateRepository) EnqueueMatchingLocalRecheckSettlement(
	ctx context.Context, expected MatchingLocalRecheckTarget, source AutomaticFallbackProviderSource,
	client RiverInserter, args river.JobArgs, options *river.InsertOpts,
) (bool, error) {
	return repository.enqueueMatchingLocalRecheckHandoff(ctx, expected, source, client, args, options, false)
}

func (repository *IncomingMatchCandidateRepository) enqueueMatchingLocalRecheckHandoff(
	ctx context.Context, expected MatchingLocalRecheckTarget, source AutomaticFallbackProviderSource,
	client RiverInserter, args river.JobArgs, options *river.InsertOpts, includeFetch bool,
) (bool, error) {
	if repository == nil || repository.db == nil || client == nil {
		return false, errors.New("enqueue Local matching recheck handoff: repository and River client are required")
	}
	inserted := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("enqueue Local matching recheck handoff: lock provider configuration: %w", err)
		}
		current, err := matchingLocalRecheckHandoffCurrentTx(ctx, tx, expected.ID, expected.Next, source, true)
		if err != nil {
			return err
		}
		if !current {
			return errMatchingLocalRecheckHandoffStale
		}
		pending, err := matchingLocalRecheckHandoffPendingTx(ctx, tx, expected.ID, expected.Next, source.ConfigurationIdentity, includeFetch)
		if err != nil {
			return err
		}
		if pending {
			return nil
		}
		if _, err := client.InsertTx(ctx, tx.Tx, args, options); err != nil {
			return fmt.Errorf("enqueue Local matching recheck handoff: %w", err)
		}
		inserted = true
		return nil
	})
	if errors.Is(err, errMatchingLocalRecheckHandoffStale) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return inserted, nil
}

// matchingLocalRecheckHandoffCurrentTx re-checks the due version and the exact
// captured provider source under the caller's transaction.
func matchingLocalRecheckHandoffCurrentTx(
	ctx context.Context, tx bun.Tx, id uuid.UUID, due time.Time, source AutomaticFallbackProviderSource, lock bool,
) (bool, error) {
	if id == uuid.Nil || due.IsZero() || source.ID == uuid.Nil || source.ProviderID == uuid.Nil ||
		source.Endpoint == "" || source.ConfigurationIdentity == "" {
		return false, nil
	}
	var stored struct {
		State string    `bun:"state"`
		Next  time.Time `bun:"next_recheck_at"`
	}
	obligationQuery := `SELECT state,next_recheck_at FROM matching_local_recheck WHERE id=?`
	if lock {
		obligationQuery += ` FOR UPDATE`
	}
	err := tx.NewRaw(obligationQuery, id).Scan(ctx, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Local matching recheck handoff target: %w", err)
	}
	if stored.State != "waiting" || !stored.Next.Equal(due) {
		return false, nil
	}
	var identity string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("read Local matching recheck provider configuration: %w", err)
	}
	if identity != source.ConfigurationIdentity {
		return false, nil
	}
	providerQuery := `SELECT id,provider_id,namespace,endpoint,configuration_identity FROM provider_source WHERE id=?`
	if lock {
		providerQuery += ` FOR SHARE`
	}
	var provider ProviderSource
	if err := tx.NewRaw(providerQuery, source.ID).Scan(ctx, &provider); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("read Local matching recheck provider source: %w", err)
	}
	if provider.ProviderID != source.ProviderID || provider.Endpoint != source.Endpoint ||
		provider.ConfigurationIdentity != source.ConfigurationIdentity {
		return false, nil
	}
	return true, nil
}

func matchingLocalRecheckHandoffPendingTx(
	ctx context.Context, tx bun.Tx, id uuid.UUID, due time.Time, configurationIdentity string, includeFetch bool,
) (bool, error) {
	kinds := []string{MatchingLocalRecheckSettlementJobKind}
	if includeFetch {
		kinds = append([]string{MatchingLocalRecheckFetchJobKind}, kinds...)
	}
	var pending bool
	err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM river_job
		WHERE state IN (?) AND kind IN (?) AND (args->>'recheck_id')::uuid=?
			AND (args->>'due')::timestamptz=? AND args->>'configuration_identity'=?
	)`, bun.List(matchingLocalRecheckActiveJobStates), bun.List(kinds), id, due, configurationIdentity).Scan(ctx, &pending)
	if err != nil {
		return false, fmt.Errorf("read Local matching recheck pending handoff: %w", err)
	}
	return pending, nil
}
