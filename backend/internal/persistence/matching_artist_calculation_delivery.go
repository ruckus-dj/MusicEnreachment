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
		operation, run, err := repository.lockCurrentArtistRoute(ctx, tx, runID, jobID, (CurrentArtistCalculationJobArgs{}).Kind(), riverAttempt, false, false)
		if err != nil || operation == nil {
			return err
		}
		if (run.State != "queued" && run.State != "running") ||
			(run.ActiveRiverAttempt != nil && *run.ActiveRiverAttempt == riverAttempt) {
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
		claim := MatchingDeliveryClaim{ExecutionEpoch: run.ExecutionEpoch + 1, RiverAttempt: riverAttempt}
		now := time.Now().UTC()
		if _, err := tx.NewRaw(`UPDATE matching_run SET state='running',execution_epoch=?,active_river_job_id=?,
			active_river_attempt=?,active_execution_epoch=?,updated_at=? WHERE id=?`,
			claim.ExecutionEpoch, jobID, riverAttempt, claim.ExecutionEpoch, now, runID).Exec(ctx); err != nil {
			return fmt.Errorf("claim current artist run: %w", err)
		}
		operation.State, operation.UpdatedAt = "running", now
		if operation.StartedAt == nil {
			operation.StartedAt = &now
		}
		if _, err := tx.NewUpdate().Model(operation).Column("state", "started_at", "updated_at").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("claim current artist operation: %w", err)
		}
		delivery = &CurrentArtistCalculationDelivery{GroupID: phase.GroupID, ReleaseIDs: selection.ReleaseIDs, Attempt: operation.Attempt, Claim: claim}
		return nil
	})
	return delivery, err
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
		operation, run, err := repository.lockCurrentArtistRoute(ctx, tx, runID, jobID, (CurrentArtistCalculationJobArgs{}).Kind(), delivery.Claim.RiverAttempt, false, false)
		if err != nil || operation == nil {
			return err
		}
		if operation.Attempt != delivery.Attempt || !currentArtistClaimMatches(run, jobID, delivery.Claim) {
			return nil
		}
		if park {
			if client == nil {
				return errors.New("park current artist delivery: River client is required")
			}
			phase, err := readCurrentArtistDeliveryPhase(ctx, tx, runID)
			if err != nil {
				return fmt.Errorf("park current artist delivery: read phase: %w", err)
			}
			if phase.Name != MatchingAcquisitionCurrentArtistCalculation {
				return nil
			}
			selection, err := phase.selection(false)
			if err != nil {
				return err
			}
			var wait currentArtistWait
			if err := json.Unmarshal(phase.Output, &wait); err != nil {
				return fmt.Errorf("park current artist delivery: decode wait: %w", err)
			}
			if err := reconsiderCurrentArtistDelivery(ctx, tx, client, operation, jobID, phase, selection, wait, time.Now().UTC(), true); err != nil {
				return err
			}
		} else if err := settleMatchingEvaluationDelivery(ctx, tx, operation, jobID, run.ExecutionEpoch, "stale"); err != nil {
			return err
		}
		changed = true
		return nil
	})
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
	JobID          int64
	RiverAttempt   int
	HydrationClaim *MatchingDeliveryClaim
	Attempt        int
	Revision       int64
	Recovery       bool
}

// DispatchCurrentArtistCalculationForHydration is the explicit handoff from
// canonical acquisition. The exact shortlist is taken from the durable phase,
// including a deliberately empty release-hydration shortlist.
func (repository *SetupManagerRepository) DispatchCurrentArtistCalculationForHydration(
	ctx context.Context, client RiverInserter, runID uuid.UUID, attempt int, jobID int64, claim MatchingDeliveryClaim, revision int64,
) (bool, error) {
	return repository.dispatchCurrentArtistCalculation(ctx, client, runID, currentArtistDispatch{
		JobID: jobID, RiverAttempt: claim.RiverAttempt, HydrationClaim: &claim, Attempt: attempt, Revision: revision,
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
	for attempt := 1; ; attempt++ {
		changed, err := repository.tryDispatchCurrentArtistCalculation(ctx, client, runID, dispatch)
		if attempt == 3 || ctx.Err() != nil || !errors.Is(err, errArtistWakeAdvanced) {
			return changed, err
		}
	}
}

var errArtistWakeAdvanced = errors.New("matching provider wake changed during input read")

func (repository *SetupManagerRepository) tryDispatchCurrentArtistCalculation(
	ctx context.Context, client RiverInserter, runID uuid.UUID, dispatch currentArtistDispatch,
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
		fromHydration := dispatch.HydrationClaim != nil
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
		var terminalFailure bool
		if dispatch.Recovery {
			// Don't reread inputs to settle exhausted work: the very same
			// input read may have been what exhausted the worker's budget.
			var riverState string
			if err := tx.NewRaw(`SELECT COALESCE((SELECT state::text FROM river_job WHERE id=?),'missing')`,
				dispatch.JobID).Scan(ctx, &riverState); err != nil {
				return fmt.Errorf("read current artist recovery outcome: %w", err)
			}
			terminalFailure = riverState == "discarded" || riverState == "cancelled" || wait.InterruptedWakeReused
		}
		// Read and lock live inputs before the owner rows, in publication lock
		// order. Retain the locks through the enqueue; discard all read values.
		var inputErr error
		if !dispatch.Recovery {
			_, inputErr = readCurrentArtistCalculationInputTx(ctx, tx, phase.GroupID, selection.ReleaseIDs)
		}
		kind := (MatchingEvaluationWakeArgs{}).Kind()
		if dispatch.Recovery {
			kind = "" // Either the selected compute job or its wake can be recovered.
		}
		operation, run, err := repository.lockCurrentArtistRoute(ctx, tx, runID, dispatch.JobID, kind, dispatch.RiverAttempt, dispatch.Recovery, !fromHydration && !dispatch.Recovery)
		if err != nil || operation == nil {
			return err
		}
		switch {
		case fromHydration:
			if operation.Attempt != dispatch.Attempt || !currentArtistClaimMatches(run, dispatch.JobID, *dispatch.HydrationClaim) {
				return nil
			}
		case dispatch.Recovery:
			if run.State != "queued" && run.State != "running" && run.State != "waiting_provider" {
				return nil
			}
		default:
			if run.State != "waiting_provider" {
				return nil
			}
			// A provider may have reused this queued wake while we were
			// starting. Discard old inputs before consuming either delivery.
			if phase.ProviderWakeGeneration != run.ProviderWakeGeneration {
				return errArtistWakeAdvanced
			}
		}
		now := time.Now().UTC()
		ownedJobID := dispatch.JobID
		if *run.CurrentRiverJobID != dispatch.JobID {
			// A registered provider-settlement wake can expedite a park. If
			// inputs are still missing, consume only this extra wake and keep
			// the scheduled bounded recheck. Otherwise retire both.
			if inputErr != nil && !currentArtistInputIncomplete(inputErr) && !currentArtistTargetStale(inputErr) {
				return fmt.Errorf("dispatch current artist calculation: read current inputs: %w", inputErr)
			}
			if err := consumeCurrentArtistDelivery(ctx, tx, operation, dispatch.JobID, now); err != nil {
				return err
			}
			if currentArtistInputIncomplete(inputErr) {
				return nil
			}
			ownedJobID = *run.CurrentRiverJobID
		}
		if dispatch.Recovery {
			// A discard or cancellation is a real terminal outcome, not a
			// reason to give permanently failing work a fresh River budget.
			// Completed-but-unconsumed and pruned rows have ambiguous outcomes;
			// replace at most one per application attempt.
			if terminalFailure {
				if err := failCurrentArtistDelivery(ctx, tx, operation, dispatch.JobID,
					"Matching was interrupted before completion. Retry to evaluate the current inputs."); err != nil {
					return err
				}
				changed = true
				return nil
			}
			wait.InterruptedWakeReused = true
			if err := appendCurrentArtistDeliveryPhase(ctx, tx, runID, phase.Revision, selection, wait); err != nil {
				return err
			}
			// Ambiguous ownership gets one replacement dispatcher wake, not
			// a compute job or an input read in the recovery scanner. Even a
			// persistent input reader fault now reaches a terminal delivery.
			if err := replaceCurrentArtistDelivery(ctx, tx, client, operation, dispatch.JobID,
				MatchingEvaluationWakeArgs{OperationID: runID}, nil, "waiting_provider", "waiting_provider", now); err != nil {
				return err
			}
			changed = true
			return nil
		}
		switch {
		case inputErr == nil:
			if fromHydration {
				if err := appendCurrentArtistDeliveryPhase(ctx, tx, runID, phase.Revision, selection, wait); err != nil {
					return err
				}
			}
			err = replaceCurrentArtistDelivery(ctx, tx, client, operation, ownedJobID, CurrentArtistCalculationJobArgs{OperationID: runID}, nil, "queued", "evaluation_queued", now)
		case currentArtistInputIncomplete(inputErr):
			err = reconsiderCurrentArtistDelivery(ctx, tx, client, operation, dispatch.JobID, phase, selection, wait, now, false)
		case currentArtistTargetStale(inputErr):
			err = settleMatchingEvaluationDelivery(ctx, tx, operation, ownedJobID, run.ExecutionEpoch, "stale")
		default:
			return fmt.Errorf("dispatch current artist calculation: read current inputs: %w", inputErr)
		}
		changed = err == nil
		return err
	})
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

func appendCurrentArtistDeliveryPhase(ctx context.Context, tx bun.Tx, runID uuid.UUID, revision int64, selection currentArtistSelection, wait currentArtistWait) error {
	input, err := json.Marshal(selection)
	if err != nil {
		return err
	}
	output, err := json.Marshal(wait)
	if err != nil {
		return err
	}
	result, err := tx.NewRaw(`UPDATE matching_acquisition SET current_phase=?,revision=revision+1 WHERE run_id=? AND revision=?`,
		MatchingAcquisitionCurrentArtistCalculation, runID, revision).Exec(ctx)
	if err != nil {
		return fmt.Errorf("advance current artist cursor: %w", err)
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.New("current artist acquisition cursor changed")
	}
	if _, err := tx.NewRaw(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		VALUES (?,?,?,?::jsonb,?::jsonb,'[]'::jsonb)`, runID, revision+1, MatchingAcquisitionCurrentArtistCalculation, string(input), string(output)).Exec(ctx); err != nil {
		return fmt.Errorf("append current artist shortlist phase: %w", err)
	}
	return nil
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
	ctx context.Context, tx bun.Tx, client RiverInserter, operation *Operation, jobID int64,
	phase currentArtistDeliveryPhase, selection currentArtistSelection, wait currentArtistWait, now time.Time, fromCompute bool,
) error {
	firstWait := wait.Deadline == nil
	if wait.Deadline == nil {
		deadline := now.Add(matchingRecordingHydrationTimeout)
		wait.Deadline = &deadline
	}
	if !now.Before(*wait.Deadline) {
		return failLiveCurrentMatchingDelivery(ctx, tx, operation, jobID, "Current matching inputs did not become available. Retry to reconsider them.",
			deliverydiagnostic.Facts{Reason: "retry_window_expired", RetryCondition: deliverydiagnostic.RetryDependencyReady, NextStep: deliverydiagnostic.NextCheckInputs})
	}
	if fromCompute {
		if wait.InputDisplacements >= currentArtistMaxInputDisplacements {
			return failLiveCurrentMatchingDelivery(ctx, tx, operation, jobID, "Current matching inputs kept changing. Retry to evaluate them again.",
				deliverydiagnostic.Facts{Reason: "inputs_changed", RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs})
		}
		wait.InputDisplacements++
	}
	if firstWait || fromCompute {
		if err := appendCurrentArtistDeliveryPhase(ctx, tx, operation.ID, phase.Revision, selection, wait); err != nil {
			return err
		}
	}
	next := now
	if !fromCompute {
		next = now.Add(time.Minute)
		if next.After(*wait.Deadline) {
			next = *wait.Deadline
		}
	}
	return replaceCurrentArtistDelivery(ctx, tx, client, operation, jobID, MatchingEvaluationWakeArgs{OperationID: operation.ID},
		&river.InsertOpts{Queue: MatchingLocalQueue, ScheduledAt: next}, "waiting_provider", "waiting_provider", now)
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
	if err := appendCurrentArtistDeliveryPhase(ctx, tx, operation.ID, phase.Revision, selection, currentArtistWait{}); err != nil {
		return err
	}
	operation.Attempt++
	operation.SafeError, operation.StartedAt, operation.FinishedAt = nil, nil, nil
	operation.BytesCompleted, operation.BytesTotal = 0, nil
	return enqueueCurrentArtistDelivery(ctx, tx, client, operation, MatchingEvaluationWakeArgs{OperationID: operation.ID},
		nil, "waiting_provider", "waiting_provider", time.Now().UTC())
}
