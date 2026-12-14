package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

const MatchingAcquisitionCurrentArtistCalculation = "artist_current_calculation"

// A waiting dispatcher is paced by its deadline, but a graph that is complete
// and changes at every commit could otherwise cycle jobs until that deadline.
const currentArtistMaxInputDisplacements = 3

// CurrentArtistCalculationJobArgs intentionally carry no input versions, scores,
// provider receipts, or shortlist. A replay must read the same logical selection
// and the inputs that exist at its own calculation start.
type CurrentArtistCalculationJobArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (CurrentArtistCalculationJobArgs) Kind() string { return "matching_artist_calculation_v1" }

func (CurrentArtistCalculationJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MatchingLocalQueue}
}

type currentArtistSelection struct {
	ReleaseIDs []string `json:"release_ids"`
}

type currentArtistDeliveryPhase struct {
	ProviderWakeGeneration int64           `bun:"provider_wake_generation"`
	GroupID                uuid.UUID       `bun:"group_id"`
	Name                   string          `bun:"phase"`
	Revision               int64           `bun:"revision"`
	Input                  json.RawMessage `bun:"input"`
	Output                 json.RawMessage `bun:"output"`
}

type currentArtistWait struct {
	Deadline              *time.Time `json:"reconsider_until,omitempty"`
	InterruptedWakeReused bool       `json:"interrupted_wake_reused,omitempty"`
	InputDisplacements    int        `json:"input_displacements,omitempty"`
}

// CurrentArtistCalculationDelivery is the logical selection for one exact
// compute claim, not a snapshot of its calculation inputs.
type CurrentArtistCalculationDelivery struct {
	GroupID    uuid.UUID
	ReleaseIDs []string
	Attempt    int
	Claim      MatchingDeliveryClaim
}

func (repository *SetupManagerRepository) ClaimCurrentArtistCalculationDelivery(
	ctx context.Context, runID uuid.UUID, jobID int64, riverAttempt int,
) (*CurrentArtistCalculationDelivery, error) {
	var delivery *CurrentArtistCalculationDelivery
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		observed, err := observeCurrentClaim(ctx, tx, runID, jobID, (CurrentArtistCalculationJobArgs{}).Kind(), riverAttempt, false)
		if err != nil || observed == nil {
			return err
		}
		if observed.runState != "queued" && observed.runState != "running" {
			return nil
		}
		phase, err := readCurrentArtistDeliveryPhase(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && phase.Name != MatchingAcquisitionCurrentArtistCalculation {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim current artist delivery: read phase: %w", err)
		}
		selection, err := phase.selection(false)
		if err != nil {
			return err
		}
		claim, err := observed.claim(ctx, tx, phase.Name, phase.Revision)
		if err != nil {
			return err
		}
		delivery = &CurrentArtistCalculationDelivery{GroupID: phase.GroupID, ReleaseIDs: selection.ReleaseIDs, Attempt: observed.attempt, Claim: claim}
		return nil
	})
	if errors.Is(err, errMatchingClaimLost) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return delivery, nil
}

// SettleCurrentArtistCalculationWithoutResult consumes only the exact compute
// claim. Missing input and an effective change at commit go back to the
// dispatcher. A superseding result or lost target settles stale. The scored
// result is never retried.
func (repository *SetupManagerRepository) SettleCurrentArtistCalculationWithoutResult(
	ctx context.Context, client RiverInserter, runID uuid.UUID, jobID int64, delivery CurrentArtistCalculationDelivery, cause error, started bool,
) (bool, error) {
	park := !started && currentArtistInputIncomplete(cause) ||
		started && errors.Is(cause, ErrCurrentArtistCalculationInputsChanged)
	stale := currentArtistTargetStale(cause)
	if !park && !stale {
		return false, cause
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		route, err := observeCurrentArtistRoute(ctx, tx, runID,
			currentArtistDispatch{JobID: jobID, RiverAttempt: delivery.Claim.RiverAttempt, Attempt: delivery.Attempt, Claim: &delivery.Claim},
			(CurrentArtistCalculationJobArgs{}).Kind())
		if err != nil || route == nil {
			return err
		}
		route.retryWake = false
		phase, err := readCurrentArtistDeliveryPhase(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && phase.Name != MatchingAcquisitionCurrentArtistCalculation {
			return nil
		}
		if err != nil {
			return fmt.Errorf("settle current artist delivery: read phase: %w", err)
		}
		route.phase = phase
		next := currentArtistTransition{state: "succeeded"}
		now := time.Now().UTC()
		if park {
			if client == nil {
				return errors.New("park current artist delivery: River client is required")
			}
			selection, err := phase.selection(false)
			if err != nil {
				return err
			}
			var wait currentArtistWait
			if err := json.Unmarshal(phase.Output, &wait); err != nil {
				return fmt.Errorf("park current artist delivery: decode wait: %w", err)
			}
			next = reconsiderCurrentArtistDelivery(runID, selection, wait, now, true)
		}
		if err := route.transition(ctx, tx, client, next, now); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if errors.Is(err, errMatchingClaimLost) {
		return false, nil
	}
	return changed && err == nil, err
}

func readCurrentArtistDeliveryPhase(ctx context.Context, tx bun.Tx, runID uuid.UUID) (currentArtistDeliveryPhase, error) {
	var phase currentArtistDeliveryPhase
	err := tx.NewRaw(`SELECT target.group_id, phase.phase, phase.revision, phase.input, phase.output, run.provider_wake_generation
		FROM matching_acquisition acquisition
		JOIN matching_run run ON run.id=acquisition.run_id
		JOIN matching_acquisition_phase phase ON phase.run_id=run.id AND phase.revision=acquisition.revision AND phase.phase=acquisition.current_phase
		JOIN matching_run_target target ON target.run_id=run.id
		WHERE run.id=? AND run.operation_id=run.id AND run.quiesced_at IS NULL
			AND acquisition.intent_version=2 AND run.immutable_plan->>'mode'='automatic'
			AND (SELECT count(*) FROM matching_run_target WHERE run_id=run.id)=1`,
		runID).Scan(ctx, &phase)
	return phase, err
}

func (phase currentArtistDeliveryPhase) selection(fromHydration bool) (currentArtistSelection, error) {
	var selection currentArtistSelection
	if fromHydration {
		var manifest struct {
			Mode string   `json:"canonical_mode"`
			IDs  []string `json:"ranked_release_ids"`
		}
		if err := json.Unmarshal(phase.Input, &manifest); err != nil || manifest.Mode != "canonical_artist_v1" || manifest.IDs == nil ||
			(phase.Name == MatchingAcquisitionReleaseHydration && len(manifest.IDs) != 0) {
			return selection, errors.New("invalid canonical artist shortlist phase")
		}
		selection.ReleaseIDs = manifest.IDs
		slices.Sort(selection.ReleaseIDs)
	} else if err := json.Unmarshal(phase.Input, &selection); err != nil || selection.ReleaseIDs == nil {
		return selection, errors.New("invalid saved current artist shortlist")
	}
	if len(selection.ReleaseIDs) > MatchingReleaseShortlistLimit || !slices.IsSorted(selection.ReleaseIDs) {
		return selection, errors.New("invalid current artist shortlist size or order")
	}
	for i, id := range selection.ReleaseIDs {
		if !validCanonicalID(id) || i > 0 && id == selection.ReleaseIDs[i-1] {
			return selection, errors.New("invalid current artist shortlist identity")
		}
	}
	return selection, nil
}

type currentArtistDispatch struct {
	JobID        int64
	RiverAttempt int
	Claim        *MatchingDeliveryClaim
	Attempt      int
	Revision     int64
	Recovery     bool
}

// DispatchCurrentArtistCalculationForHydration is the explicit handoff from
// canonical acquisition. The exact shortlist is taken from the durable phase,
// including a deliberately empty release-hydration shortlist.
func (repository *SetupManagerRepository) DispatchCurrentArtistCalculationForHydration(
	ctx context.Context, client RiverInserter, runID uuid.UUID, attempt int, jobID int64, claim MatchingDeliveryClaim, revision int64,
) (bool, error) {
	return repository.dispatchCurrentArtistCalculation(ctx, client, runID, currentArtistDispatch{
		JobID: jobID, RiverAttempt: claim.RiverAttempt, Claim: &claim, Attempt: attempt, Revision: revision,
	})
}

// ContinueCurrentArtistCalculationForWake intercepts existing matching wakes
// once they belong to the current-values route. They must never claim legacy
// acquisition or enter the old sealed evaluator.
func (repository *SetupManagerRepository) ContinueCurrentArtistCalculationForWake(
	ctx context.Context, client RiverInserter, runID uuid.UUID, jobID int64, riverAttempt int,
) (handled, changed bool, err error) {
	err = repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM matching_acquisition WHERE run_id=? AND current_phase=?
	)`, runID, MatchingAcquisitionCurrentArtistCalculation).Scan(ctx, &handled)
	if err != nil || !handled {
		return handled, false, err
	}
	changed, err = repository.dispatchCurrentArtistCalculation(ctx, client, runID, currentArtistDispatch{JobID: jobID, RiverAttempt: riverAttempt})
	return handled, changed, err
}

func (repository *SetupManagerRepository) dispatchCurrentArtistCalculation(
	ctx context.Context, client RiverInserter, runID uuid.UUID, dispatch currentArtistDispatch,
) (bool, error) {
	var execution currentArtistDispatchExecution
	for attempt := 1; ; attempt++ {
		changed, err := repository.tryDispatchCurrentArtistCalculation(ctx, client, runID, dispatch, &execution)
		if attempt == 3 || ctx.Err() != nil || !errors.Is(err, errArtistWakeAdvanced) {
			return changed, err
		}
	}
}

var errArtistWakeAdvanced = errors.New("matching provider wake changed during input read")

type currentArtistDispatchExecution struct {
	observed    bool
	attemptedAt *time.Time
}

func (execution *currentArtistDispatchExecution) matches(attemptedAt *time.Time) bool {
	if !execution.observed {
		execution.observed, execution.attemptedAt = true, attemptedAt
		return true
	}
	return sameCurrentArtistStart(execution.attemptedAt, attemptedAt)
}

func (repository *SetupManagerRepository) tryDispatchCurrentArtistCalculation(
	ctx context.Context, client RiverInserter, runID uuid.UUID, dispatch currentArtistDispatch, execution *currentArtistDispatchExecution,
) (bool, error) {
	if client == nil {
		return false, errors.New("dispatch current artist calculation: River client is required")
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingRunSources(ctx, tx, runID); err != nil {
			return err
		}
		fromHydration := dispatch.Claim != nil
		route, err := observeCurrentArtistRoute(ctx, tx, runID, dispatch, (MatchingEvaluationWakeArgs{}).Kind())
		if err != nil || route == nil {
			return err
		}
		// A generation retry rereads the inputs; it is not permission to
		// act for a new River execution with the same attempt number.
		if !execution.matches(route.jobStart) {
			return nil
		}
		phase, err := readCurrentArtistDeliveryPhase(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("dispatch current artist calculation: read phase: %w", err)
		}
		if fromHydration {
			if phase.Revision != dispatch.Revision ||
				(phase.Name != MatchingAcquisitionArtistRecordingHydration && phase.Name != MatchingAcquisitionReleaseHydration) {
				return nil
			}
		} else if phase.Name != MatchingAcquisitionCurrentArtistCalculation {
			return nil
		}
		if dispatch.Recovery && phase.Revision != dispatch.Revision {
			return nil
		}
		if route.retryWake && phase.ProviderWakeGeneration != route.run.ProviderWakeGeneration {
			return errArtistWakeAdvanced
		}
		route.phase = phase
		selection, err := phase.selection(fromHydration)
		if err != nil {
			return err
		}
		var wait currentArtistWait
		if !fromHydration {
			if err := json.Unmarshal(phase.Output, &wait); err != nil {
				return fmt.Errorf("dispatch current artist calculation: decode wait: %w", err)
			}
		}
		if dispatch.Recovery {
			// Don't reread inputs to settle exhausted work: the very same
			// input read may have been what exhausted the worker's budget.
			var next currentArtistTransition
			if route.jobState == "discarded" || route.jobState == "cancelled" || wait.InterruptedWakeReused {
				next = currentArtistTransition{
					state:   "failed",
					failure: "Matching was interrupted before completion. Retry to evaluate the current inputs.",
				}
			} else {
				// Completed-but-unconsumed and missing jobs are ambiguous.
				// Give at most one replacement dispatcher wake, never compute.
				wait.InterruptedWakeReused = true
				next = currentArtistTransition{
					state: "waiting_provider", stage: "waiting_provider", job: MatchingEvaluationWakeArgs{OperationID: runID},
					phase: &wait, selection: selection,
				}
			}
			err := route.transition(ctx, tx, client, next, time.Now().UTC())
			changed = err == nil
			return err
		}
		// Keep input locks in publication order, before making owner writes.
		// Retain the locks through the enqueue; discard all read values.
		_, inputErr := readCurrentArtistCalculationInputTx(ctx, tx, phase.GroupID, selection.ReleaseIDs)
		now := time.Now().UTC()
		var next currentArtistTransition
		switch {
		case inputErr == nil:
			next = currentArtistTransition{
				state: "queued", stage: "evaluation_queued", job: CurrentArtistCalculationJobArgs{OperationID: runID},
			}
			if fromHydration {
				next.phase, next.selection = &wait, selection
			}
		case currentArtistInputIncomplete(inputErr):
			if route.extraWake() {
				return route.consumeIncompleteExtraWake(ctx, tx, now)
			}
			next = reconsiderCurrentArtistDelivery(runID, selection, wait, now, false)
		case currentArtistTargetStale(inputErr):
			next = currentArtistTransition{state: "succeeded"}
		default:
			return fmt.Errorf("dispatch current artist calculation: read current inputs: %w", inputErr)
		}
		err = route.transition(ctx, tx, client, next, now)
		changed = err == nil
		return err
	})
	if errors.Is(err, errMatchingClaimLost) {
		return false, nil
	}
	return changed && err == nil, err
}

func currentArtistInputIncomplete(err error) bool {
	return errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingRecordingCardsUnavailable) ||
		errors.Is(err, ErrMatchingTargetNeedsRefresh)
}

func currentArtistTargetStale(err error) bool {
	return errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrIncomingMatchingTargetInactive)
}

// lockCurrentArtistRoute serializes exact registered River delivery ownership.
// The only exception to a live matching River row is recovery of a terminal or
// missing row already named by the operation and run. A provider-settlement
// wake is allowed to expedite an unclaimed parked dispatcher, never compute.
func (repository *SetupManagerRepository) lockCurrentArtistRoute(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, jobID int64, kind string, riverAttempt int, recovery, allowParkedWake bool,
) (*Operation, matchingClaimRun, error) {
	var run matchingClaimRun
	if jobID < 1 {
		return nil, run, nil
	}
	var job struct {
		Kind    string
		State   string
		Attempt int
		Exact   bool
	}
	err := tx.NewRaw(`SELECT kind,state,attempt,
		queue=? AND args=jsonb_build_object('operation_id', ?::text) AS exact
		FROM river_job WHERE id=? FOR UPDATE`, MatchingLocalQueue, runID.String(), jobID).Scan(ctx, &job)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if !recovery {
			return nil, run, nil
		}
	case err != nil:
		return nil, run, fmt.Errorf("lock current artist River job: %w", err)
	case !job.Exact || (kind != "" && job.Kind != kind) ||
		(kind == "" && job.Kind != (CurrentArtistCalculationJobArgs{}).Kind() && job.Kind != (MatchingEvaluationWakeArgs{}).Kind()):
		return nil, run, nil
	case recovery:
		if job.State != "completed" && job.State != "cancelled" && job.State != "discarded" {
			return nil, run, nil
		}
	default:
		if job.State != "running" || riverAttempt < 1 || job.Attempt != riverAttempt {
			return nil, run, nil
		}
	}
	operation, err := repository.GetOperationForUpdate(ctx, tx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, run, nil
	}
	if err != nil {
		return nil, run, err
	}
	if operation.Kind != (MatchingEvaluationWakeArgs{}).Kind() || operation.RiverJobID == nil ||
		(operation.State != "queued" && operation.State != "running") {
		return nil, run, nil
	}
	err = tx.NewRaw(`SELECT state,execution_epoch,active_river_job_id,active_river_attempt,active_execution_epoch,current_river_job_id,quiesced_at,provider_wake_generation
		FROM matching_run WHERE id=? FOR UPDATE`, runID).Scan(ctx, &run)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, run, nil
	}
	if err != nil {
		return nil, run, fmt.Errorf("lock current artist run: %w", err)
	}
	if run.QuiescedAt != nil || run.CurrentRiverJobID == nil || *run.CurrentRiverJobID != *operation.RiverJobID ||
		run.ActiveRiverJobID != nil && *run.ActiveRiverJobID != jobID {
		return nil, run, nil
	}
	if *run.CurrentRiverJobID != jobID && (!allowParkedWake || run.State != "waiting_provider" || run.ActiveRiverJobID != nil) {
		return nil, run, nil
	}
	var deliveryID int64
	err = tx.NewRaw(`SELECT id FROM matching_delivery WHERE run_id=? AND river_job_id=?
		AND operation_attempt=? AND consumed_at IS NULL FOR UPDATE`, runID, jobID, operation.Attempt).Scan(ctx, &deliveryID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, run, nil
	}
	if err != nil {
		return nil, run, fmt.Errorf("lock current artist registration: %w", err)
	}
	return operation, run, nil
}

func currentArtistClaimMatches(run matchingClaimRun, jobID int64, claim MatchingDeliveryClaim) bool {
	return run.State == "running" && claim.ExecutionEpoch > 0 && claim.RiverAttempt > 0 &&
		run.ExecutionEpoch == claim.ExecutionEpoch && run.ActiveEpoch != nil && *run.ActiveEpoch == claim.ExecutionEpoch &&
		run.ActiveRiverJobID != nil && *run.ActiveRiverJobID == jobID && run.ActiveRiverAttempt != nil && *run.ActiveRiverAttempt == claim.RiverAttempt
}

func appendCurrentArtistDeliveryPhase(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, expectedPhase string, revision int64,
	selection currentArtistSelection, wait currentArtistWait,
) error {
	input, err := json.Marshal(selection)
	if err != nil {
		return err
	}
	output, err := json.Marshal(wait)
	if err != nil {
		return err
	}
	if err := writeCurrentMatchingRow(ctx, tx, "advance current artist cursor",
		`UPDATE matching_acquisition SET current_phase=?,revision=revision+1 WHERE run_id=? AND current_phase=? AND revision=?`,
		MatchingAcquisitionCurrentArtistCalculation, runID, expectedPhase, revision); err != nil {
		return err
	}
	return writeCurrentMatchingRow(ctx, tx, "append current artist shortlist phase",
		`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		VALUES (?,?,?,?::jsonb,?::jsonb,'[]'::jsonb)`, runID, revision+1, MatchingAcquisitionCurrentArtistCalculation, string(input), string(output))
}

func replaceCurrentArtistDelivery(
	ctx context.Context, tx bun.Tx, client RiverInserter, operation *Operation, oldJobID int64, args river.JobArgs, opts *river.InsertOpts,
	state, stage string, now time.Time,
) error {
	if err := consumeCurrentArtistDelivery(ctx, tx, operation, oldJobID, now); err != nil {
		return err
	}
	return enqueueCurrentArtistDelivery(ctx, tx, client, operation, args, opts, state, stage, now)
}

func enqueueCurrentArtistDelivery(
	ctx context.Context, tx bun.Tx, client RiverInserter, operation *Operation, args river.JobArgs, opts *river.InsertOpts,
	state, stage string, now time.Time,
) error {
	job, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return fmt.Errorf("enqueue current artist delivery: %w", err)
	}
	if job == nil || job.Job == nil || job.Job.ID < 1 {
		return errors.New("enqueue current artist delivery: River job is missing")
	}
	newJobID := job.Job.ID
	if _, err := tx.NewRaw(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,?)`,
		operation.ID, newJobID, operation.Attempt).Exec(ctx); err != nil {
		return fmt.Errorf("register current artist delivery: %w", err)
	}
	if _, err := tx.NewRaw(`UPDATE matching_run SET state=?,current_river_job_id=?,active_river_job_id=NULL,
		active_river_attempt=NULL,active_execution_epoch=NULL,updated_at=? WHERE id=?`,
		state, newJobID, now, operation.ID).Exec(ctx); err != nil {
		return fmt.Errorf("replace current artist run delivery: %w", err)
	}
	operation.State, operation.Stage, operation.RiverJobID, operation.UpdatedAt = "queued", stage, &newJobID, now
	if _, err := tx.NewUpdate().Model(operation).Column("state", "stage", "river_job_id", "updated_at", "attempt",
		"safe_error", "started_at", "finished_at", "bytes_completed", "bytes_total").WherePK().Exec(ctx); err != nil {
		return fmt.Errorf("replace current artist operation delivery: %w", err)
	}
	return nil
}

func reconsiderCurrentArtistDelivery(
	runID uuid.UUID, selection currentArtistSelection, wait currentArtistWait, now time.Time, fromCompute bool,
) currentArtistTransition {
	firstWait := wait.Deadline == nil
	if wait.Deadline == nil {
		deadline := now.Add(matchingRecordingHydrationTimeout)
		wait.Deadline = &deadline
	}
	if !now.Before(*wait.Deadline) {
		return currentArtistTransition{
			state: "failed", failure: "Current matching inputs did not become available. Retry to reconsider them.",
			facts: deliverydiagnostic.Facts{Reason: "retry_window_expired", RetryCondition: deliverydiagnostic.RetryDependencyReady, NextStep: deliverydiagnostic.NextCheckInputs},
		}
	}
	if fromCompute {
		if wait.InputDisplacements >= currentArtistMaxInputDisplacements {
			return currentArtistTransition{
				state: "failed", failure: "Current matching inputs kept changing. Retry to evaluate them again.",
				facts: deliverydiagnostic.Facts{Reason: "inputs_changed", RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs},
			}
		}
		wait.InputDisplacements++
	}
	next := now
	if !fromCompute {
		next = now.Add(time.Minute)
		if next.After(*wait.Deadline) {
			next = *wait.Deadline
		}
	}
	transition := currentArtistTransition{
		state: "waiting_provider", stage: "waiting_provider", job: MatchingEvaluationWakeArgs{OperationID: runID},
		opts: &river.InsertOpts{Queue: MatchingLocalQueue, ScheduledAt: next},
	}
	if firstWait || fromCompute {
		transition.phase, transition.selection = &wait, selection
	}
	return transition
}

// Recovery has no live execution of this matching job to acknowledge.
func failLiveCurrentMatchingDelivery(ctx context.Context, tx bun.Tx, operation *Operation, jobID int64, safeMessage string, facts deliverydiagnostic.Facts) error {
	if err := writeMatchingFailureDiagnosticTx(ctx, tx, operation, jobID, facts); err != nil {
		return err
	}
	return failCurrentArtistDelivery(ctx, tx, operation, jobID, safeMessage)
}

func failCurrentArtistDelivery(ctx context.Context, tx bun.Tx, operation *Operation, jobID int64, safeMessage string) error {
	now := time.Now().UTC()
	if err := consumeCurrentArtistDelivery(ctx, tx, operation, jobID, now); err != nil {
		return err
	}
	if _, err := tx.NewRaw(`UPDATE matching_run SET state='failed',active_river_job_id=NULL,
		active_river_attempt=NULL,active_execution_epoch=NULL,updated_at=? WHERE id=?`, now, operation.ID).Exec(ctx); err != nil {
		return fmt.Errorf("fail current artist run: %w", err)
	}
	operation.State, operation.Stage, operation.SafeError, operation.FinishedAt, operation.UpdatedAt = "failed", "failed", &safeMessage, &now, now
	if _, err := tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "updated_at").WherePK().Exec(ctx); err != nil {
		return fmt.Errorf("fail current artist operation: %w", err)
	}
	return nil
}

func consumeCurrentArtistDelivery(ctx context.Context, tx bun.Tx, operation *Operation, jobID int64, now time.Time) error {
	result, err := tx.NewRaw(`UPDATE matching_delivery SET consumed_at=?
		WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL`,
		now, operation.ID, jobID, operation.Attempt).Exec(ctx)
	if err != nil {
		return fmt.Errorf("consume current artist delivery: %w", err)
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.New("current artist delivery registration changed")
	}
	return nil
}

func retryCurrentArtistCalculationTx(ctx context.Context, tx bun.Tx, client RiverInserter, operation *Operation, phase currentArtistDeliveryPhase) error {
	selection, err := phase.selection(false)
	if err != nil {
		return err
	}
	if err := preserveScanPipelineOperationEnd(ctx, tx, operation); err != nil {
		return err
	}
	if err := appendCurrentArtistDeliveryPhase(ctx, tx, operation.ID, phase.Name, phase.Revision, selection, currentArtistWait{}); err != nil {
		return err
	}
	operation.Attempt++
	operation.SafeError, operation.StartedAt, operation.FinishedAt = nil, nil, nil
	operation.BytesCompleted, operation.BytesTotal = 0, nil
	return enqueueCurrentArtistDelivery(ctx, tx, client, operation, MatchingEvaluationWakeArgs{OperationID: operation.ID},
		nil, "waiting_provider", "waiting_provider", time.Now().UTC())
}
