package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

const (
	MatchingLocalRecheckFetchJobKind      = "matching_local_recheck_fetch_v1"
	MatchingLocalRecheckSettlementJobKind = "matching_local_recheck_settlement_v1"
	MatchingLocalRecheckQueue             = "matching-local-recheck"

	MatchingLocalRecheckMaxRetrievalBytes = 2 << 20
)

// MatchingLocalRecheckFetchArgs claims an exact version of an obligation, not
// the provider configuration or comparison inputs from dispatch time.
type MatchingLocalRecheckFetchArgs struct {
	RecheckID uuid.UUID `json:"recheck_id"`
	Due       time.Time `json:"due"`
}

func (MatchingLocalRecheckFetchArgs) Kind() string { return MatchingLocalRecheckFetchJobKind }

// MatchingLocalRecheckSettlementArgs identifies exactly one accepted retrieval.
type MatchingLocalRecheckSettlementArgs struct {
	RecheckID uuid.UUID `json:"recheck_id"`
	Due       time.Time `json:"due"`
	HandoffID uuid.UUID `json:"handoff_id"`
}

func (MatchingLocalRecheckSettlementArgs) Kind() string { return MatchingLocalRecheckSettlementJobKind }

// MatchingLocalRecheckHandoff holds only the bounded projection needed to
// resume scoring. The typed projection is owned by the service.
type MatchingLocalRecheckHandoff struct {
	ID        uuid.UUID       `bun:"id"`
	Failure   string          `bun:"failure"`
	Retrieval json.RawMessage `bun:"retrieval"`
}

var matchingLocalRecheckActiveJobStates = []string{"available", "pending", "running", "retryable", "scheduled"}

// Delivery queries use r for the obligation and j for the River row. Only a
// settlement for the owned, current-source handoff may suppress redispatch.
const matchingLocalRecheckExactClaimSQL = `j.args->>'recheck_id'=r.id::text
	AND COALESCE(j.args->>'due_at',j.args->>'due')::timestamptz=r.next_recheck_at`

const matchingLocalRecheckOwnsDeliverySQL = `(j.kind<>'` + MatchingLocalRecheckSettlementJobKind + `' OR EXISTS (
	SELECT 1 FROM matching_local_recheck_handoff h
	WHERE h.recheck_id=r.id AND h.due_at=r.next_recheck_at AND h.id::text=j.args->>'handoff_id'
	  AND h.configuration_identity=(SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity')
))`

func matchingLocalRecheckHandoffOptions(queue string) *river.InsertOpts {
	return &river.InsertOpts{
		Queue: queue, MaxAttempts: 1,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
			rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled,
		}},
	}
}

// ReadMatchingLocalRecheckHandoffTarget reads the exact due row, current source
// and comparison inputs in a single snapshot. If there is an applicable
// handoff, the fetch need not repeat HTTP and settlement can check its ID.
func (repository *IncomingMatchCandidateRepository) ReadMatchingLocalRecheckHandoffTarget(
	ctx context.Context, id uuid.UUID, due time.Time, source AutomaticFallbackProviderSource,
) (*MatchingLocalRecheckTarget, *MatchingLocalRecheckHandoff, error) {
	var target *MatchingLocalRecheckTarget
	var handoff *MatchingLocalRecheckHandoff
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		target, handoff, err = readMatchingLocalRecheckHandoffTx(ctx, tx, id, due, source, false)
		return err
	})
	return target, handoff, err
}

// DispatchMatchingLocalRecheck reuses an applicable result even if the previous
// settlement delivery has disappeared or exhausted its attempts.
func (repository *IncomingMatchCandidateRepository) DispatchMatchingLocalRecheck(
	ctx context.Context, expected MatchingLocalRecheckTarget, source AutomaticFallbackProviderSource, client RiverInserter,
) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		target, handoff, err := readMatchingLocalRecheckHandoffTx(ctx, tx, expected.ID, expected.Next, source, true)
		if err != nil || target == nil {
			return err
		}
		if handoff != nil {
			return insertMatchingLocalRecheckSettlementTx(ctx, tx, client, target, handoff.ID)
		}
		if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
			return err
		}
		args := MatchingLocalRecheckFetchArgs{RecheckID: target.ID, Due: target.Next.UTC()}
		_, err = client.InsertTx(ctx, tx.Tx, args, MusicBrainzFetchOpts(source.Endpoint, matchingLocalRecheckHandoffOptions(MusicBrainzFetchQueue)))
		return err
	})
}

// SaveMatchingLocalRecheckHandoff records evidence and its delivery together.
// The due row is the only writer lock: independent targets do not conflict.
func (repository *IncomingMatchCandidateRepository) SaveMatchingLocalRecheckHandoff(
	ctx context.Context, expected MatchingLocalRecheckTarget, source AutomaticFallbackProviderSource,
	retrieval json.RawMessage, failure string, client RiverInserter,
) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		target, handoff, err := readMatchingLocalRecheckHandoffTx(ctx, tx, expected.ID, expected.Next, source, true)
		if err != nil || target == nil {
			return err
		}
		if target.LocalDigest != expected.LocalDigest || target.CaptureDigest != expected.CaptureDigest || target.Threshold != expected.Threshold {
			return nil
		}
		if handoff == nil {
			threshold, err := CanonicalMatchingLayoutThreshold(target.Threshold)
			if err != nil {
				return err
			}
			handoff = &MatchingLocalRecheckHandoff{ID: uuid.New()}
			var encoded any
			if retrieval != nil {
				encoded = string(retrieval)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO matching_local_recheck_handoff
				(recheck_id,id,due_at,provider_source_id,provider_id,endpoint,configuration_identity,threshold,local_digest,failure,retrieval)
				VALUES (?,?,?,?,?,?,?,?,?,?,?::jsonb)
				ON CONFLICT (recheck_id) DO UPDATE SET
					id=EXCLUDED.id,due_at=EXCLUDED.due_at,provider_source_id=EXCLUDED.provider_source_id,
					provider_id=EXCLUDED.provider_id,endpoint=EXCLUDED.endpoint,configuration_identity=EXCLUDED.configuration_identity,
					threshold=EXCLUDED.threshold,local_digest=EXCLUDED.local_digest,failure=EXCLUDED.failure,retrieval=EXCLUDED.retrieval`,
				target.ID, handoff.ID, target.Next, source.ID, source.ProviderID, source.Endpoint,
				source.ConfigurationIdentity, threshold, matchingLocalRecheckHandoffDigest(target), failure, encoded); err != nil {
				return fmt.Errorf("save Local matching recheck retrieval: %w", err)
			}
		}
		return insertMatchingLocalRecheckSettlementTx(ctx, tx, client, target, handoff.ID)
	})
}

func insertMatchingLocalRecheckSettlementTx(
	ctx context.Context, tx bun.Tx, client RiverInserter, target *MatchingLocalRecheckTarget, handoffID uuid.UUID,
) error {
	args := MatchingLocalRecheckSettlementArgs{RecheckID: target.ID, Due: target.Next.UTC(), HandoffID: handoffID}
	_, err := client.InsertTx(ctx, tx.Tx, args, matchingLocalRecheckHandoffOptions(MatchingLocalRecheckQueue))
	return err
}

func readMatchingLocalRecheckHandoffTx(ctx context.Context, tx bun.Tx, id uuid.UUID, due time.Time,
	source AutomaticFallbackProviderSource, lock bool,
) (*MatchingLocalRecheckTarget, *MatchingLocalRecheckHandoff, error) {
	if id == uuid.Nil || due.IsZero() || source.ID == uuid.Nil || source.ConfigurationIdentity == "" {
		return nil, nil, nil
	}
	if lock {
		var owned uuid.UUID
		err := tx.NewRaw(`SELECT id FROM matching_local_recheck
			WHERE id=? AND next_recheck_at=? AND state='waiting' FOR UPDATE`, id, due).Scan(ctx, &owned)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
	}
	var current bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM provider_source p JOIN app_setting s ON s.setting_name='musicbrainz_config_identity'
		WHERE p.id=? AND p.provider_id=? AND p.endpoint=? AND p.configuration_identity=?
		  AND s.setting_value=p.configuration_identity
	)`, source.ID, source.ProviderID, source.Endpoint, source.ConfigurationIdentity).Scan(ctx, &current); err != nil || !current {
		return nil, nil, err
	}
	target, _, err := readMatchingLocalRecheckTarget(ctx, tx, id, false)
	if err != nil || target == nil || !target.Next.Equal(due) {
		return nil, nil, err
	}
	target.ProviderConfigurationIdentity = source.ConfigurationIdentity
	threshold, err := CanonicalMatchingLayoutThreshold(target.Threshold)
	if err != nil {
		return nil, nil, err
	}
	var handoff MatchingLocalRecheckHandoff
	err = tx.NewRaw(`SELECT id,failure,retrieval FROM matching_local_recheck_handoff
		WHERE recheck_id=? AND due_at=? AND provider_source_id=? AND provider_id=? AND endpoint=?
		  AND configuration_identity=? AND threshold=? AND local_digest=?`,
		id, due, source.ID, source.ProviderID, source.Endpoint, source.ConfigurationIdentity, threshold, matchingLocalRecheckHandoffDigest(target)).
		Scan(ctx, &handoff)
	if errors.Is(err, sql.ErrNoRows) {
		return target, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return target, &handoff, nil
}

// local_digest in the handoff is a witness for both sides of the Local input:
// the incumbent catalog layout and the current analysis for the held files.
func matchingLocalRecheckHandoffDigest(target *MatchingLocalRecheckTarget) string {
	return target.LocalDigest + ":" + target.CaptureDigest
}
