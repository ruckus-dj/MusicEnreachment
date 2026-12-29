package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

var errMatchingClaimLost = errors.New("matching delivery ownership changed")

func writeCurrentMatchingRow(ctx context.Context, tx bun.Tx, target, query string, args ...any) error {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", target, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count %s: %w", target, err)
	}
	if n != 1 {
		return errMatchingClaimLost
	}
	return nil
}

// Only use this for an operation CAS paired with a required same-run CAS
// using artistSearchRunMutation in the same transaction. The run CAS bumps
// the revision after locking the run, matching provider wake settlement's order.
// The operation notification still commits (or rolls back) with both writes.
func writeCurrentMatchingOperationBeforeRun(ctx context.Context, tx bun.Tx, target, query string, args ...any) error {
	return writeCurrentMatchingRow(ctx, tx, target,
		`WITH operation_write AS (`+query+` RETURNING id)
		SELECT `+operationChangeNotifySQL+` FROM operation_write`, args...)
}

func writeCurrentMatchingAuthorityRow(
	ctx context.Context, tx bun.Tx, mutation artistSearchMutation, target, query string, args ...any,
) error {
	result, err := artistSearchWrite(tx, mutation, query, args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", target, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count %s: %w", target, err)
	}
	if n != 1 {
		return errMatchingClaimLost
	}
	return nil
}

// Keep the incoming registration distinct from a parked delivery it replaces.
type currentClaimObservation struct {
	runID                                         uuid.UUID
	jobID                                         int64
	queue, kind                                   string
	startedAt                                     *time.Time
	riverAttempt                                  int
	attemptedAt, previousStart                    *time.Time
	attempt                                       int
	state, stage, runState                        string
	current, epoch, registration                  int64
	parked, activeJob, activeEpoch, previousClaim *int64
	activeAttempt                                 *int
	parkedClaim                                   *int64
	parkedStart                                   *time.Time
}

func observeCurrentClaim(ctx context.Context, tx bun.Tx, id uuid.UUID, jobID int64, kind string, attempt int, allowParked bool) (*currentClaimObservation, error) {
	if jobID < 1 || attempt < 1 {
		return nil, nil
	}
	o := &currentClaimObservation{runID: id, jobID: jobID, kind: kind, riverAttempt: attempt}
	err := tx.NewRaw(`SELECT j.queue,op.started_at,j.attempted_at, op.attempt,op.state,op.stage,r.state,r.current_river_job_id,
		r.execution_epoch,r.active_river_job_id,r.active_river_attempt,r.active_execution_epoch,
		d.id,d.claimed_execution_epoch,d.claimed_attempted_at,parked.id,parked.claimed_execution_epoch,parked.claimed_attempted_at
		FROM matching_run r JOIN operation op ON op.id=r.operation_id
		JOIN matching_delivery d ON d.run_id=r.id AND d.operation_attempt=op.attempt AND d.consumed_at IS NULL
		JOIN river_job j ON j.id=d.river_job_id
		LEFT JOIN matching_delivery parked ON parked.run_id=r.id AND parked.operation_attempt=op.attempt
			AND parked.river_job_id=r.current_river_job_id AND parked.consumed_at IS NULL AND parked.id<>d.id
		WHERE r.id=? AND op.id=r.id AND op.kind='matching_evaluation_v1' AND op.state IN ('queued','running')
			AND r.quiesced_at IS NULL AND r.current_river_job_id=op.river_job_id
			AND (r.active_river_job_id IS NULL OR r.active_river_job_id=j.id)
			AND (r.current_river_job_id=j.id OR (? AND r.state='waiting_provider'
				AND r.active_river_job_id IS NULL AND parked.id IS NOT NULL))
			AND j.id=? AND j.kind=? AND (j.queue=? OR (? AND j.queue=? AND j.id=r.current_river_job_id))
			AND j.state='running' AND j.attempt=?
			AND j.args=jsonb_build_object('operation_id',op.id::text)`, id, allowParked, jobID, kind, MatchingLocalQueue, allowParked, MusicBrainzFetchQueue, attempt).
		Scan(ctx, &o.queue, &o.startedAt, &o.attemptedAt, &o.attempt, &o.state, &o.stage, &o.runState, &o.current, &o.epoch,
			&o.activeJob, &o.activeAttempt, &o.activeEpoch, &o.registration, &o.previousClaim, &o.previousStart,
			&o.parked, &o.parkedClaim, &o.parkedStart)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("observe matching claim: %w", err)
	}
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok &&
		(!stamp.Valid() || stamp.JobID != jobID || stamp.Attempt != attempt || o.attemptedAt == nil || !stamp.AttemptedAt.Equal(*o.attemptedAt)) {
		return nil, nil
	}
	// River can reoffer a job after shutdown even with MaxAttempts=1.
	// Leave an interrupted calculation registered for terminal recovery.
	// Only a dispatcher wake can be claimed again.
	if o.previousClaim != nil && kind != (MatchingEvaluationWakeArgs{}).Kind() {
		return nil, nil
	}
	// A repeated attempt number is a new execution only if both start
	// times are known and the registered claim belongs to the old one.
	if o.activeAttempt != nil && (*o.activeAttempt > attempt || *o.activeAttempt == attempt &&
		(o.previousClaim == nil || *o.previousClaim != o.epoch || o.previousStart == nil ||
			o.attemptedAt == nil || !o.attemptedAt.After(*o.previousStart))) {
		return nil, nil
	}
	return o, nil
}

func (o *currentClaimObservation) claim(ctx context.Context, tx bun.Tx, phase string, revision int64) (MatchingDeliveryClaim, error) {
	claim := MatchingDeliveryClaim{ExecutionEpoch: o.epoch + 1, RiverAttempt: o.riverAttempt}
	now := time.Now().UTC()
	write := func(target, query string, args ...any) error {
		return writeCurrentMatchingRow(ctx, tx, "claim matching "+target, query, args...)
	}
	if err := write("execution", `UPDATE river_job SET metadata=jsonb_set(metadata,'{melotrove_matching_epoch}',to_jsonb(?::bigint),true)
		WHERE id=? AND kind=? AND queue=? AND state='running' AND attempt=? AND attempted_at IS NOT DISTINCT FROM ?
		AND args=jsonb_build_object('operation_id',?::text)`, claim.ExecutionEpoch, o.jobID, o.kind, o.queue, o.riverAttempt, o.attemptedAt, o.runID); err != nil {
		return MatchingDeliveryClaim{}, err
	}
	if err := writeCurrentMatchingOperationBeforeRun(ctx, tx, "claim matching operation",
		`UPDATE operation SET state='running',started_at=COALESCE(started_at,?),updated_at=?,river_job_id=?
		WHERE id=? AND kind='matching_evaluation_v1' AND attempt=? AND river_job_id=? AND state=? AND stage=?`,
		now, now, o.jobID, o.runID, o.attempt, o.current, o.state, o.stage); err != nil {
		return MatchingDeliveryClaim{}, err
	}
	if err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunMutation, "claim matching run",
		`UPDATE matching_run SET state='running',execution_epoch=?,current_river_job_id=?,
		active_river_job_id=?,active_river_attempt=?,active_execution_epoch=?,updated_at=?
		WHERE id=? AND operation_id=id AND execution_epoch=? AND current_river_job_id=? AND state=? AND quiesced_at IS NULL
		AND active_river_job_id IS NOT DISTINCT FROM ? AND active_river_attempt IS NOT DISTINCT FROM ?
		AND active_execution_epoch IS NOT DISTINCT FROM ?`, claim.ExecutionEpoch, o.jobID, o.jobID, o.riverAttempt, claim.ExecutionEpoch, now,
		o.runID, o.epoch, o.current, o.runState, o.activeJob, o.activeAttempt, o.activeEpoch); err != nil {
		return MatchingDeliveryClaim{}, err
	}
	// Cursor writers also own the run. Check in a new statement after the
	// run CAS so an advance committed while that write waited is visible.
	if err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "claim matching registration",
		`UPDATE matching_delivery SET claimed_execution_epoch=?,claimed_attempted_at=?
		WHERE id=? AND run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL
		AND claimed_execution_epoch IS NOT DISTINCT FROM ? AND claimed_attempted_at IS NOT DISTINCT FROM ?
		AND EXISTS (SELECT 1 FROM matching_acquisition WHERE run_id=? AND current_phase=? AND revision=?)`,
		claim.ExecutionEpoch, o.attemptedAt, o.registration, o.runID, o.jobID, o.attempt, o.previousClaim, o.previousStart, o.runID, phase, revision); err != nil {
		return MatchingDeliveryClaim{}, err
	}
	if o.parked != nil {
		if err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "claim matching parked delivery",
			`UPDATE matching_delivery SET consumed_at=?
			WHERE id=? AND run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL
			AND claimed_execution_epoch IS NOT DISTINCT FROM ? AND claimed_attempted_at IS NOT DISTINCT FROM ?`,
			now, *o.parked, o.runID, o.current, o.attempt, o.parkedClaim, o.parkedStart); err != nil {
			return MatchingDeliveryClaim{}, err
		}
	}
	if o.queue == MusicBrainzFetchQueue {
		if phase != MatchingAcquisitionCurrentFallbackWait || o.startedAt == nil {
			return MatchingDeliveryClaim{}, errMatchingClaimLost
		}
		claim.RecordingDeadline = o.startedAt.Add(matchingRecordingHydrationTimeout)
	}
	if o.startedAt == nil {
		o.startedAt = &now
	}
	return claim, nil
}
