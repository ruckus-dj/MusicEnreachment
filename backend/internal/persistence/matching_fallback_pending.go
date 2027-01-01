package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// A terminal notification can be late or lost. Use the normal recovery CAS
// before locking the successor. A bare reservation is never proof of success.
func (repository *SetupManagerRepository) recoverBlockedFallbackOwner(ctx context.Context, client RiverInserter, runID uuid.UUID, key string) error {
	var candidate matchingRuntimeRecoveryCandidate
	err := repository.db.NewRaw(`SELECT r.id AS run_id,o.attempt AS operation_attempt,
		a.revision,a.current_phase,r.current_river_job_id
		FROM matching_run_target current_target
		JOIN incoming_matching_generation g ON g.group_id=current_target.group_id AND g.current_run_id=current_target.run_id
		JOIN matching_run_target prior ON prior.group_id=g.group_id AND prior.target_generation<current_target.target_generation
		JOIN matching_run r ON r.id=prior.run_id
		JOIN operation o ON o.id=r.operation_id AND o.river_job_id=r.current_river_job_id
		JOIN matching_acquisition a ON a.run_id=r.id
		LEFT JOIN river_job j ON j.id=r.current_river_job_id
		WHERE current_target.run_id=? AND r.quiesced_at IS NULL
		AND a.current_phase IN ('fallback_current_wait','fallback_current_calculation')
		AND r.pending_artist_decision->'fallback'='true'::jsonb
		AND r.pending_artist_decision->>'automatic_score_key'=?
		AND r.pending_artist_decision->'reservation_job_id'=g.blocked_mb_scores->?::text
		AND (j.id IS NULL OR j.state IN ('completed','cancelled','discarded'))`, runID, key, key).Scan(ctx, &candidate)
	if errors.Is(err, sql.ErrNoRows) || err == nil && candidate.CurrentJob == nil {
		return nil
	}
	if err != nil {
		return err
	}
	return repository.recoverCurrentFallbackDelivery(ctx, client, candidate)
}

// Only a complete projection with a different key permits another score.
// Missing cards, a dirty target and a changed witness alone do not.
var ErrCurrentFallbackScoreChanged = fmt.Errorf("fallback score projection changed: %w", ErrCurrentFallbackCalculationInputsChanged)

// The generation row is already locked. Observe the reservation and its
// owner in one snapshot, without locking a predecessor that may be settling.
// A live calculation permits waiting only, never reuse or release of its key.
func canWaitForFallbackReservation(ctx context.Context, tx bun.Tx, route currentFallbackCalculationRoute, key string) (bool, error) {
	var wait bool
	// If settlement won the race since ReserveAutomaticScore, the same key
	// is already free. The next worker must still reserve its own live key.
	err := tx.NewRaw(`SELECT NOT jsonb_exists(g.blocked_mb_scores,?) OR EXISTS (
		SELECT FROM matching_run_target t JOIN matching_run r ON r.id=t.run_id
		JOIN operation o ON o.id=r.operation_id
		JOIN matching_acquisition a ON a.run_id=r.id
		WHERE t.group_id=g.group_id AND t.target_generation<? AND r.quiesced_at IS NULL
		AND o.state IN ('queued','running') AND r.state IN ('queued','running','waiting_provider')
		AND a.current_phase IN ('fallback_current_wait','fallback_current_calculation')
		AND o.river_job_id=r.current_river_job_id
		AND EXISTS (SELECT FROM matching_delivery owned WHERE owned.run_id=r.id
			AND owned.river_job_id=r.current_river_job_id AND owned.operation_attempt=o.attempt AND owned.consumed_at IS NULL)
		AND ((r.pending_artist_decision->'fallback'='true'::jsonb
		AND r.pending_artist_decision->>'automatic_score_key'=?
		AND r.pending_artist_decision->'attempt'=to_jsonb(o.attempt)
		AND r.pending_artist_decision->'generation'=to_jsonb(t.target_generation)
		AND r.pending_artist_decision->'phase_revision'=to_jsonb(a.revision)
		AND r.pending_artist_decision->'reservation_job_id'=g.blocked_mb_scores->?::text)
		OR (r.pending_artist_decision IS NULL AND a.current_phase='fallback_current_calculation'
			AND r.state='running' AND o.state='running' AND o.kind='matching_evaluation_v1'
			AND r.active_river_job_id=r.current_river_job_id
			AND r.active_execution_epoch=r.execution_epoch AND EXISTS (
				SELECT FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id
				WHERE d.run_id=r.id AND d.operation_attempt=o.attempt AND d.consumed_at IS NULL
				AND d.claimed_execution_epoch=r.execution_epoch AND d.claimed_attempted_at=j.attempted_at
				AND j.id=r.active_river_job_id AND to_jsonb(j.id)=g.blocked_mb_scores->?::text
				AND j.state='running' AND j.attempt=r.active_river_attempt
				AND j.kind=? AND j.queue=? AND j.args=jsonb_build_object('operation_id',r.id::text)
				AND j.metadata->'melotrove_matching_epoch'=to_jsonb(r.execution_epoch)
				AND NOT jsonb_exists(j.metadata,'cancel_attempted_at')))))
		FROM incoming_matching_generation g WHERE g.group_id=?`,
		key, route.Generation, key, key, key, (CurrentFallbackCalculationJobArgs{}).Kind(), MatchingLocalQueue, route.GroupID).Scan(ctx, &wait)
	return wait, err
}

func (route currentFallbackCalculationRoute) decodeDecision(runID uuid.UUID) (*pendingArtistDecision, error) {
	var d pendingArtistDecision
	if decodeStrictJSON(route.Pending, &d) != nil || !d.Fallback || d.Version != 1 || d.RecoveryVersion != 0 ||
		!d.valid() || d.Order < 1 || d.ReservationJob < 1 || d.RunID != runID || d.GroupID != route.GroupID ||
		d.Attempt != route.Attempt || d.Authority != route.Authority || d.Generation != route.Generation ||
		d.Revision != route.Revision || route.CurrentJob == nil ||
		route.Phase == MatchingAcquisitionCurrentFallbackCalculation && d.ReservationJob != *route.CurrentJob {
		return nil, errors.New("invalid pending fallback decision")
	}
	canonical, err := json.Marshal(d)
	if err != nil || !sameJSONValue(canonical, route.Pending) {
		return nil, errors.New("invalid pending fallback decision format")
	}
	return &d, nil
}

func (route currentFallbackCalculationRoute) matchesStart(start CurrentFallbackCalculationStart) bool {
	d := route.decision
	if d == nil {
		return start.Pending == nil
	}
	return start.Order == d.Order && reflect.DeepEqual(start.Pending, &d.ArtistScoreDecision)
}

func (route currentFallbackCalculationRoute) obsoleteDecision(generation currentFallbackGeneration) bool {
	return route.decision != nil && route.decision.Order <= generation.Committed
}

// First displacement after scoring. transferDecision will CAS the exact
// reservation in the transaction consuming this delivery and issuing its wake.
func (o *currentArtistRoute) attachFallbackDecision(route currentFallbackCalculationRoute, delivery CurrentFallbackCalculationDelivery, order int64) error {
	if delivery.Scored == nil {
		if o.decision != nil && order != 0 && order != o.decision.Order {
			return errors.New("fallback decision order changed")
		}
		return nil
	}
	if o.decision != nil || route.Phase != MatchingAcquisitionCurrentFallbackCalculation ||
		order < 1 || !delivery.Scored.valid() || route.Attempt != delivery.Attempt || delivery.JobID != o.owned.jobID {
		return errors.New("invalid displaced fallback decision")
	}
	o.decision = &pendingArtistDecision{
		ArtistScoreDecision: *delivery.Scored, Version: 1, Fallback: true, ReservationJob: delivery.JobID,
		RunID: o.operation.ID, GroupID: route.GroupID, Attempt: delivery.Attempt, Order: order,
		Generation: route.Generation, Revision: route.Revision, Authority: route.Authority,
	}
	return nil
}

// Generic failure bypasses route.transition. The target generations, operation,
// run and registration are already locked. Never clear an unproven attempt.
func retireFallbackDecision(ctx context.Context, tx bun.Tx, runID uuid.UUID) error {
	route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
	if err != nil {
		return err
	}
	d := route.decision
	if d == nil {
		return errors.New("missing fallback decision at settlement")
	}
	if err := clearAutomaticScore(ctx, tx, d.GroupID, d.Key, d.ReservationJob); err != nil {
		return err
	}
	return writeCurrentMatchingRow(ctx, tx, "retire fallback decision",
		`UPDATE matching_run SET pending_artist_decision=NULL WHERE id=? AND pending_artist_decision IS NOT NULL`, runID)
}
