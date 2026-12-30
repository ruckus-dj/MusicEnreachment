package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

type currentArtistRegistration struct {
	id, jobID int64
	epoch     *int64
	start     *time.Time
}

type currentMatchingCursor struct {
	phase    string
	revision int64
}

type currentArtistRoute struct {
	decision          *pendingArtistDecision
	operation         Operation
	run               matchingClaimRun
	cursor            currentMatchingCursor
	incoming, owned   currentArtistRegistration
	jobKind, jobState string
	jobQueue          string
	jobAttempt        int
	jobStart          *time.Time
	jobMissing        bool
	retryWake         bool
}

// Observe the incoming registration and the operation's current registration in
// the same snapshot. They are separate when a provider adds an expedited wake.
func observeCurrentArtistRoute(
	ctx context.Context, tx bun.Tx, id uuid.UUID, dispatch currentArtistDispatch, kind string,
) (*currentArtistRoute, error) {
	jobID := dispatch.JobID
	if jobID < 1 {
		return nil, nil
	}
	o := &currentArtistRoute{
		operation: Operation{ID: id},
		incoming:  currentArtistRegistration{jobID: jobID},
		retryWake: !dispatch.Recovery,
	}
	var jobExact bool
	err := tx.NewRaw(`SELECT op.attempt,op.state,op.stage,op.started_at,r.state,r.current_river_job_id,
		r.execution_epoch,r.active_river_job_id,r.active_river_attempt,r.active_execution_epoch,r.provider_wake_generation,
		d.id,d.claimed_execution_epoch,d.claimed_attempted_at,
		owned.id,owned.claimed_execution_epoch,owned.claimed_attempted_at,
		j.id IS NULL,COALESCE(j.queue,''),COALESCE(j.kind,''),COALESCE(j.state::text,''),COALESCE(j.attempt,0),j.attempted_at,
		COALESCE((j.queue=? OR (? AND j.queue=? AND j.id=r.current_river_job_id)) AND j.args=jsonb_build_object('operation_id',op.id::text),false)
		FROM matching_run r JOIN operation op ON op.id=r.operation_id
		JOIN matching_delivery d ON d.run_id=r.id AND d.operation_attempt=op.attempt
			AND d.river_job_id=? AND d.consumed_at IS NULL
		JOIN matching_delivery owned ON owned.run_id=r.id AND owned.operation_attempt=op.attempt
			AND owned.river_job_id=r.current_river_job_id AND owned.consumed_at IS NULL
		LEFT JOIN river_job j ON j.id=d.river_job_id
		WHERE r.id=? AND op.id=r.id AND op.kind='matching_evaluation_v1' AND op.state IN ('queued','running')
			AND r.current_river_job_id=op.river_job_id AND r.quiesced_at IS NULL
			AND (r.active_river_job_id IS NULL OR r.active_river_job_id=d.river_job_id)`,
		MatchingLocalQueue, dispatch.FallbackWake, MusicBrainzFetchQueue, jobID, id).
		Scan(ctx, &o.operation.Attempt, &o.operation.State, &o.operation.Stage, &o.operation.StartedAt, &o.run.State, &o.owned.jobID,
			&o.run.ExecutionEpoch, &o.run.ActiveRiverJobID, &o.run.ActiveRiverAttempt, &o.run.ActiveEpoch, &o.run.ProviderWakeGeneration,
			&o.incoming.id, &o.incoming.epoch, &o.incoming.start,
			&o.owned.id, &o.owned.epoch, &o.owned.start,
			&o.jobMissing, &o.jobQueue, &o.jobKind, &o.jobState, &o.jobAttempt, &o.jobStart, &jobExact)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("observe current artist delivery: %w", err)
	}
	o.operation.RiverJobID, o.run.CurrentRiverJobID = &o.owned.jobID, &o.owned.jobID

	if dispatch.Recovery {
		if o.extraWake() || o.operation.Attempt != dispatch.Attempt {
			return nil, nil
		}
		switch o.run.State {
		case "queued", "running", "waiting_provider":
		default:
			return nil, nil
		}
		terminal := o.jobState == "completed" || o.jobState == "cancelled" || o.jobState == "discarded"
		matchingKind := o.jobKind == kind
		if kind == "" {
			matchingKind = o.jobKind == (MatchingEvaluationWakeArgs{}).Kind() || o.jobKind == (CurrentArtistCalculationJobArgs{}).Kind()
		}
		if !o.jobMissing && (!jobExact || !matchingKind || !terminal) {
			return nil, nil
		}
		return o, nil
	}
	if !jobExact || o.jobKind != kind || o.jobState != "running" ||
		dispatch.RiverAttempt < 1 || o.jobAttempt != dispatch.RiverAttempt {
		return nil, nil
	}
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok &&
		(!stamp.Valid() || stamp.JobID != jobID || stamp.Attempt != o.jobAttempt ||
			o.jobStart == nil || !stamp.AttemptedAt.Equal(*o.jobStart)) {
		return nil, nil
	}
	claim := dispatch.Claim
	if claim != nil {
		if o.extraWake() || !o.matchesClaim(dispatch.Attempt, *claim) {
			return nil, nil
		}
	} else if kind == (MatchingEvaluationWakeArgs{}).Kind() &&
		(o.run.State != "waiting_provider" || o.extraWake() && o.run.ActiveRiverJobID != nil) {
		return nil, nil
	}
	return o, nil
}

func (o *currentArtistRoute) extraWake() bool {
	return o.incoming.id != o.owned.id
}

func (o *currentArtistRoute) matchesClaim(attempt int, claim MatchingDeliveryClaim) bool {
	if o.operation.Attempt != attempt || !currentArtistClaimMatches(o.run, o.incoming.jobID, claim) {
		return false
	}
	// Legacy hydration claims do not stamp the registration. For a stamped
	// compute claim, a reused attempt number alone cannot acknowledge it.
	if o.incoming.epoch == nil {
		return o.jobKind == (MatchingEvaluationWakeArgs{}).Kind()
	}
	return *o.incoming.epoch == claim.ExecutionEpoch && sameCurrentArtistStart(o.incoming.start, o.jobStart)
}

func sameCurrentArtistStart(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

type currentArtistTransition struct {
	discard       bool
	state, stage  string
	job           river.JobArgs
	opts          *river.InsertOpts
	failure       string
	facts         deliverydiagnostic.Facts
	phase         *currentArtistWait
	selection     currentArtistSelection
	advanceCursor func(context.Context, bun.Tx) error
}

func (o *currentArtistRoute) transition(
	ctx context.Context, tx bun.Tx, client RiverInserter, next currentArtistTransition, now time.Time,
) error {
	if err := o.markExecutionConsumed(ctx, tx); err != nil {
		return err
	}
	newJobID := o.owned.jobID
	if next.state == "failed" && o.extraWake() {
		// The expedited wake proved the failure. Both registrations are
		// consumed below, but only the running execution owns its diagnostic.
		newJobID = o.incoming.jobID
	}
	if next.job != nil {
		job, err := client.InsertTx(ctx, tx.Tx, next.job, next.opts)
		if err != nil {
			return fmt.Errorf("enqueue current artist delivery: %w", err)
		}
		if job == nil || job.Job == nil || job.Job.ID < 1 {
			return errors.New("enqueue current artist delivery: River job is missing")
		}
		newJobID = job.Job.ID
	}
	if err := o.updateOperation(ctx, tx, next, newJobID, now); err != nil {
		return err
	}
	if err := o.updateRun(ctx, tx, next, newJobID, now); err != nil {
		return err
	}

	// Cursor writers also own the run. Check the original cursor in a fresh
	// statement after the run write; a snapshot taken before waiting on that
	// write could otherwise validate a phase that a competitor just advanced.
	if next.phase != nil {
		if err := appendCurrentArtistDeliveryPhase(ctx, tx, o.operation.ID, o.cursor.phase, o.cursor.revision, next.selection, *next.phase); err != nil {
			return err
		}
	}
	if next.advanceCursor != nil {
		if err := next.advanceCursor(ctx, tx); err != nil {
			return err
		}
	}
	if next.facts != (deliverydiagnostic.Facts{}) {
		if next.state == "failed" && o.extraWake() {
			o.operation.RiverJobID = &newJobID
		}
		if err := writeMatchingFailureDiagnosticTx(ctx, tx, &o.operation, o.incoming.jobID, next.facts); err != nil {
			return err
		}
	}
	advanced := next.phase != nil || next.advanceCursor != nil
	if err := o.consume(ctx, tx, o.incoming, now, advanced); err != nil {
		return err
	}
	if o.extraWake() {
		if err := o.consume(ctx, tx, o.owned, now, advanced); err != nil {
			return err
		}
	}
	if next.job == nil {
		return nil
	}
	return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "register current artist delivery",
		`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,?)`,
		o.operation.ID, newJobID, o.operation.Attempt)
}

func (o *currentArtistRoute) markExecutionConsumed(ctx context.Context, tx bun.Tx) error {
	if o.jobMissing {
		return nil // Checked as absence by the registration consumption.
	}
	// Record which registration this exact River execution consumed. It is
	// written before the operation/run to preserve the existing owner order.
	return writeCurrentMatchingRow(ctx, tx, "acknowledge current artist River delivery",
		`UPDATE river_job SET metadata=jsonb_set(metadata,'{melotrove_matching_consumed}',to_jsonb(?::bigint),true)
		WHERE id=? AND kind=? AND queue=? AND state=? AND attempt=? AND attempted_at IS NOT DISTINCT FROM ?
		AND args=jsonb_build_object('operation_id',?::text)`,
		o.incoming.id, o.incoming.jobID, o.jobKind, o.jobQueue, o.jobState, o.jobAttempt, o.jobStart, o.operation.ID)
}

const currentArtistOperationOwner = `id=? AND kind='matching_evaluation_v1' AND attempt=? AND river_job_id=? AND state=? AND stage=?
	AND started_at IS NOT DISTINCT FROM ?`

func (o *currentArtistRoute) operationOwnerArgs() []any {
	return []any{o.operation.ID, o.operation.Attempt, o.owned.jobID, o.operation.State, o.operation.Stage, o.operation.StartedAt}
}

func (o *currentArtistRoute) updateOperation(
	ctx context.Context, tx bun.Tx, next currentArtistTransition, newJobID int64, now time.Time,
) error {
	set := "state='queued',stage=?,river_job_id=?,updated_at=?"
	args := []any{next.stage, newJobID, now}
	switch next.state {
	case "failed":
		set = "state='failed',stage='failed',safe_error=?,finished_at=?,updated_at=?,river_job_id=?"
		args = []any{next.failure, now, now, newJobID}
	case "succeeded":
		set = "state='succeeded',stage='stale',safe_error=NULL,provider_delivery_claimed_at=NULL,finished_at=?,updated_at=?"
		args = []any{now, now}
	}
	return writeCurrentMatchingOperationBeforeRun(ctx, tx, "transition current artist operation",
		`UPDATE operation SET `+set+` WHERE `+currentArtistOperationOwner, append(args, o.operationOwnerArgs()...)...)
}

const currentArtistRunOwner = `id=? AND operation_id=id AND execution_epoch=? AND current_river_job_id=? AND state=? AND quiesced_at IS NULL
	AND active_river_job_id IS NOT DISTINCT FROM ? AND active_river_attempt IS NOT DISTINCT FROM ?
	AND active_execution_epoch IS NOT DISTINCT FROM ?`

func (o *currentArtistRoute) runOwnerArgs() []any {
	return []any{o.operation.ID, o.run.ExecutionEpoch, o.owned.jobID, o.run.State,
		o.run.ActiveRiverJobID, o.run.ActiveRiverAttempt, o.run.ActiveEpoch}
}

func (o *currentArtistRoute) updateRun(ctx context.Context, tx bun.Tx, next currentArtistTransition, newJobID int64, now time.Time) error {
	args := []any{next.state, newJobID, now}
	query := `UPDATE matching_run SET state=?,current_river_job_id=?,active_river_job_id=NULL,
		active_river_attempt=NULL,active_execution_epoch=NULL,updated_at=?`
	if o.decision != nil {
		pending, err := o.transferDecision(ctx, tx, next, newJobID)
		if err != nil {
			return err
		}
		query += ",pending_artist_decision=?::jsonb"
		args = append(args, pending)
	}
	query += " WHERE " + currentArtistRunOwner
	args = append(args, o.runOwnerArgs()...)
	// Only live dispatch consumes an input observation. Recovery and
	// parking a displaced calculation neither use nor reset the wake
	// generation. A concurrent wake must not strand their existing owner.
	if o.retryWake {
		query += ` AND provider_wake_generation=?`
		args = append(args, o.run.ProviderWakeGeneration)
	}
	err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunMutation, "transition current artist run", query, args...)
	if errors.Is(err, errMatchingClaimLost) {
		return o.classifyRunMiss(ctx, tx)
	}
	return err
}

func (o *currentArtistRoute) classifyRunMiss(ctx context.Context, tx bun.Tx) error {
	if !o.retryWake {
		return errMatchingClaimLost
	}
	var newerWake bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_run WHERE `+currentArtistRunOwner+
		` AND provider_wake_generation<>?)`, append(o.runOwnerArgs(), o.run.ProviderWakeGeneration)...).Scan(ctx, &newerWake); err != nil {
		return fmt.Errorf("check current artist wake generation: %w", err)
	}
	if newerWake {
		return errArtistWakeAdvanced
	}
	return errMatchingClaimLost
}

const currentArtistRegistrationOwner = `id=? AND run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL
	AND claimed_execution_epoch IS NOT DISTINCT FROM ? AND claimed_attempted_at IS NOT DISTINCT FROM ?`

func (o *currentArtistRoute) registrationOwnerArgs(d currentArtistRegistration) []any {
	return []any{d.id, o.operation.ID, d.jobID, o.operation.Attempt, d.epoch, d.start}
}

const currentArtistCursorMatches = `EXISTS (SELECT 1 FROM matching_acquisition WHERE run_id=? AND current_phase=? AND revision=?)`

func (o *currentArtistRoute) consume(ctx context.Context, tx bun.Tx, d currentArtistRegistration, now time.Time, advanced bool) error {
	query := `UPDATE matching_delivery SET consumed_at=? WHERE ` + currentArtistRegistrationOwner
	args := append([]any{now}, o.registrationOwnerArgs(d)...)
	if !advanced {
		query += ` AND ` + currentArtistCursorMatches
		args = append(args, o.operation.ID, o.cursor.phase, o.cursor.revision)
	}
	if o.jobMissing {
		query += ` AND NOT EXISTS (SELECT 1 FROM river_job WHERE id=?)`
		args = append(args, o.incoming.jobID)
	}
	return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "consume current artist registration", query, args...)
}

func (o *currentArtistRoute) consumeIncompleteExtraWake(ctx context.Context, tx bun.Tx, now time.Time) error {
	if err := o.markExecutionConsumed(ctx, tx); err != nil {
		return err
	}
	// Acknowledge progress on the run so this consumption serializes with a
	// provider advancing the wake generation. Keep the parked owner and its
	// schedule intact.
	args := append([]any{now}, o.runOwnerArgs()...)
	err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunMutation, "acknowledge expedited artist wake on run",
		`UPDATE matching_run SET updated_at=? WHERE `+currentArtistRunOwner+` AND provider_wake_generation=?`,
		append(args, o.run.ProviderWakeGeneration)...)
	if errors.Is(err, errMatchingClaimLost) {
		return o.classifyRunMiss(ctx, tx)
	}
	if err != nil {
		return err
	}
	guards := `EXISTS (SELECT 1 FROM operation WHERE ` + currentArtistOperationOwner + `)
		AND EXISTS (SELECT 1 FROM matching_delivery WHERE ` + currentArtistRegistrationOwner + `)
		AND ` + currentArtistCursorMatches
	guardArgs := append(o.operationOwnerArgs(), o.registrationOwnerArgs(o.owned)...)
	guardArgs = append(guardArgs, o.operation.ID, o.cursor.phase, o.cursor.revision)
	args = append([]any{now}, o.registrationOwnerArgs(o.incoming)...)
	return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "consume expedited artist wake",
		`UPDATE matching_delivery SET consumed_at=? WHERE `+currentArtistRegistrationOwner+` AND `+guards,
		append(args, guardArgs...)...)
}
