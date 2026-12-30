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
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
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
	Recheck     bool      `json:"recheck,omitempty"`
}

func (CurrentArtistCalculationJobArgs) Kind() string { return "matching_artist_calculation_v1" }

func (CurrentArtistCalculationJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MatchingLocalQueue, MaxAttempts: 1}
}

type currentArtistSelection struct {
	ReleaseIDs            []string                       `json:"release_ids"`
	RecoveryVersion       int                            `json:"recovery_version,omitempty"`
	RecoveryDependencies  *MatchingCanonicalDependencies `json:"recovery_dependencies,omitempty"`
	RecoveryGroupRevision string                         `json:"recovery_group_revision,omitempty"`
}

type currentArtistDeliveryPhase struct {
	Bound                  bool            `bun:"bound"`
	Pending                json.RawMessage `bun:"pending_artist_decision"`
	Generation             int64           `bun:"target_generation"`
	Authority              int64           `bun:"authority_revision"`
	SourceID               uuid.UUID       `bun:"provider_source_id"`
	Identity               string          `bun:"provider_configuration_identity"`
	ProviderWakeGeneration int64           `bun:"provider_wake_generation"`
	GroupID                uuid.UUID       `bun:"group_id"`
	Name                   string          `bun:"phase"`
	Revision               int64           `bun:"revision"`
	Input                  json.RawMessage `bun:"input"`
	Output                 json.RawMessage `bun:"output"`
}

type currentArtistWait struct {
	RecordingWave         *int64     `json:"recording_wave,omitempty"`
	Deadline              *time.Time `json:"reconsider_until,omitempty"`
	InterruptedWakeReused bool       `json:"interrupted_wake_reused,omitempty"`
	InputDisplacements    int        `json:"input_displacements,omitempty"`
}

// CurrentArtistCalculationDelivery is the logical selection for one exact
// compute claim, not a snapshot of its calculation inputs.
type CurrentArtistCalculationDelivery struct {
	PendingOrder    int64
	Revision        int64
	Generation      int64
	RecoveryVersion int
	GroupID         uuid.UUID
	ReleaseIDs      []string
	Attempt         int
	Claim           MatchingDeliveryClaim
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
		pending, err := phase.pendingDecision(runID, observed.attempt, selection)
		if err != nil {
			return err
		}
		delivery = &CurrentArtistCalculationDelivery{
			Revision: phase.Revision, Generation: phase.Generation, GroupID: phase.GroupID, ReleaseIDs: selection.ReleaseIDs,
			Attempt: observed.attempt, Claim: claim, RecoveryVersion: selection.RecoveryVersion,
		}
		if pending != nil {
			delivery.PendingOrder = pending.Order
		}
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
		if len(phase.Pending) != 0 {
			return errors.New("pending artist decision requires fenced publication")
		}
		route.cursor = currentMatchingCursor{phase: phase.Name, revision: phase.Revision}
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
			wait, err := phase.calculationWait()
			if err != nil {
				return fmt.Errorf("park current artist delivery: decode wait: %w", err)
			}
			origin := artistPreScore
			if started {
				origin = artistPostScore
			}
			next = reconsiderCurrentArtistDelivery(runID, selection, wait, now, origin, cause)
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
	err := tx.NewRaw(`SELECT target.group_id, phase.phase, phase.revision, phase.input, phase.output, run.provider_wake_generation,
			target.reconciliation_generation IS NOT NULL AS bound, run.pending_artist_decision, target.target_generation, target.authority_revision, run.provider_source_id, run.provider_configuration_identity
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
	if selection.RecoveryVersion != 0 || selection.RecoveryDependencies != nil || selection.RecoveryGroupRevision != "" {
		if selection.RecoveryVersion != policy.RecoveryPlanVersion || selection.RecoveryDependencies == nil ||
			selection.RecoveryGroupRevision == "" || !canonicalDependenciesValid(*selection.RecoveryDependencies) || len(selection.ReleaseIDs) == 0 {
			return selection, errors.New("invalid recovery selection")
		}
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
	FallbackWake bool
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
// acquisition or enter the old sealed evaluator. If the wake generation keeps
// changing, the caller can snooze the still-unconsumed delivery.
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
	if errors.Is(err, errArtistWakeAdvanced) {
		if ctx.Err() != nil {
			return handled, false, ctx.Err()
		}
		return handled, false, ErrCurrentArtistWakeInputsChanged
	}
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

// ErrCurrentArtistWakeInputsChanged means a live artist wake exhausted its
// input observation retries without consuming its delivery.
var ErrCurrentArtistWakeInputsChanged = errors.New("current artist wake inputs changed")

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
	var observation artistDecisionObservation
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		fromHydration := dispatch.Claim != nil
		scopeErr := lockMatchingRunSources(ctx, tx, runID)
		if scopeErr != nil {
			if scopeErr != ErrMatchingTargetNeedsRefresh || fromHydration {
				return scopeErr
			}
			var pending bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_run
				WHERE id=? AND pending_artist_decision IS NOT NULL)`, runID).Scan(ctx, &pending); err != nil {
				return err
			}
			if !pending {
				return scopeErr
			}
		}
		kind := (MatchingEvaluationWakeArgs{}).Kind()
		if dispatch.Recovery {
			kind = "" // Either of the artist route's two kinds can need recovery.
		}
		route, err := observeCurrentArtistRoute(ctx, tx, runID, dispatch, kind)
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
		route.cursor = currentMatchingCursor{phase: phase.Name, revision: phase.Revision}
		selection, err := phase.selection(fromHydration)
		if err != nil {
			return err
		}
		wait, err := phase.calculationWait()
		if err != nil {
			return fmt.Errorf("dispatch current artist calculation: decode wait: %w", err)
		}
		route.decision, err = phase.pendingDecision(runID, route.operation.Attempt, selection)
		if err != nil {
			return err
		}
		if scopeErr != nil {
			if route.decision == nil {
				return scopeErr
			}
			// This phase has exactly one target. Do not lock generation
			// until the authority and configuration fences below.
			if err := lockMatchingGroupRows(ctx, tx, []uuid.UUID{phase.GroupID}); err != nil {
				return err
			}
		}
		// A terminal recovery needs no provider data. A replacement wake
		// carrying a decision must still prove authority before transfer.
		terminal := dispatch.Recovery && (route.run.State != "waiting_provider" || route.jobKind == (CurrentArtistCalculationJobArgs{}).Kind() ||
			route.jobState == "discarded" || route.jobState == "cancelled" || wait.InterruptedWakeReused)
		live := CurrentArtistCalculationInput{GroupID: phase.GroupID}
		var inputErr error
		if scopeErr != nil && !terminal {
			inputErr = scopeErr
		} else if !dispatch.Recovery || !terminal && route.decision != nil {
			live, inputErr = readCurrentArtistCalculationInput(ctx, tx, runID, phase.GroupID, selection.ReleaseIDs, true)
		}
		if route.decision != nil {
			if err := lockArtistDecisionAuthority(ctx, tx, &live, inputErr); err != nil {
				return err
			}
			generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, phase.GroupID)
			if err != nil {
				return err
			}
			if !terminal {
				authorized, err := phase.authorized(ctx, tx, live, inputErr, selection, generation, route.decision.Order)
				if err != nil {
					return err
				}
				if !authorized || currentArtistTargetStale(inputErr) {
					if generation.Owned && errors.Is(inputErr, errArtistIdentificationChanged) {
						if err := followUpObsoleteMatchingDelivery(ctx, tx, runID); err != nil {
							return err
						}
					}
					observation = artistDecisionObservation{artistInputReason(inputErr, live), "stale"}
					err = route.transition(ctx, tx, client, currentArtistTransition{state: "succeeded"}, time.Now().UTC())
					changed = err == nil
					return err
				}
			}
		}
		if dispatch.Recovery {
			next := currentArtistTransition{state: "failed", failure: matchingInterrupted}
			if !terminal {
				// Replace a lost dispatcher wake at most once per attempt.
				wait.InterruptedWakeReused = true
				next = currentArtistTransition{
					state: "waiting_provider", stage: "waiting_provider", job: MatchingEvaluationWakeArgs{OperationID: runID},
					phase: &wait, selection: selection,
				}
			}
			if route.decision != nil {
				observation = artistDecisionObservation{"interrupted", next.state}
			}
			err := route.transition(ctx, tx, client, next, time.Now().UTC())
			changed = err == nil
			return err
		}
		now := time.Now().UTC()
		var unavailable currentArtistRecordingUnavailable
		if errors.As(inputErr, &unavailable) && wait.Deadline != nil && wait.RecordingWave != nil {
			changed, err = route.failRequiredRecordingOutage(ctx, tx, client, phase.GroupID, live.Projection.Source.ID,
				unavailable.missing, nil, *wait.Deadline)
			if changed && route.decision != nil {
				observation = artistDecisionObservation{"provider_unavailable", "failed"}
			}
			if changed || err != nil {
				return err
			}
		}
		var next currentArtistTransition
		switch {
		case inputErr == nil:
			next = currentArtistTransition{
				state: "queued", stage: "evaluation_queued", job: CurrentArtistCalculationJobArgs{OperationID: runID},
			}
		case currentArtistInputIncomplete(inputErr):
			if route.extraWake() {
				return route.consumeIncompleteExtraWake(ctx, tx, now)
			}
			next = reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistDispatch, inputErr)
		case errors.Is(inputErr, errArtistIdentificationChanged):
			generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, phase.GroupID)
			if err != nil {
				return err
			}
			if generation.Owned {
				if err := followUpObsoleteMatchingDelivery(ctx, tx, runID); err != nil {
					return err
				}
			}
			next = currentArtistTransition{state: "succeeded"}
		case currentArtistTargetStale(inputErr):
			next = currentArtistTransition{state: "succeeded"}
		default:
			return fmt.Errorf("dispatch current artist calculation: read current inputs: %w", inputErr)
		}
		if next.state == "queued" && wait.RecordingWave != nil {
			wait.RecordingWave = nil
			next.phase, next.selection = &wait, selection
		}
		if fromHydration && next.job != nil && next.phase == nil {
			next.phase, next.selection = &wait, selection
		}
		if route.decision != nil {
			observation = artistDecisionObservation{"dependency_ready", "queued"}
			switch next.state {
			case "waiting_provider":
				observation = artistDecisionObservation{artistInputReason(inputErr, live), "park"}
			case "failed":
				observation = artistDecisionObservation{"retry_window_expired", "failed"}
			}
		}
		err = route.transition(ctx, tx, client, next, now)
		changed = err == nil
		return err
	})
	if errors.Is(err, errMatchingClaimLost) {
		return false, nil
	}
	if changed && err == nil {
		observation.log(ctx)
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
	if err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "advance current artist cursor",
		`UPDATE matching_acquisition SET current_phase=?,revision=revision+1 WHERE run_id=? AND current_phase=? AND revision=?`,
		MatchingAcquisitionCurrentArtistCalculation, runID, expectedPhase, revision); err != nil {
		return err
	}
	return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "append current artist shortlist phase",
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
	if opts != nil && opts.Queue == MusicBrainzFetchQueue {
		if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
			return err
		}
	}
	job, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return fmt.Errorf("enqueue current artist delivery: %w", err)
	}
	if job == nil || job.Job == nil || job.Job.ID < 1 {
		return errors.New("enqueue current artist delivery: River job is missing")
	}
	newJobID := job.Job.ID
	if _, err := artistSearchWrite(tx, artistSearchRunChildMutation, `INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,?)`,
		operation.ID, newJobID, operation.Attempt).Exec(ctx); err != nil {
		return fmt.Errorf("register current artist delivery: %w", err)
	}
	if _, err := artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state=?,current_river_job_id=?,active_river_job_id=NULL,
		active_river_attempt=NULL,active_execution_epoch=NULL,updated_at=? WHERE id=?`,
		state, newJobID, now, operation.ID).Exec(ctx); err != nil {
		return fmt.Errorf("replace current artist run delivery: %w", err)
	}
	operation.State, operation.Stage, operation.RiverJobID, operation.UpdatedAt = "queued", stage, &newJobID, now
	if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "river_job_id", "updated_at", "attempt",
		"safe_error", "started_at", "finished_at", "bytes_completed", "bytes_total").WherePK()); err != nil {
		return fmt.Errorf("replace current artist operation delivery: %w", err)
	}
	return nil
}

func (phase currentArtistDeliveryPhase) calculationWait() (currentArtistWait, error) {
	var wait currentArtistWait
	switch phase.Name {
	case MatchingAcquisitionArtistRecordingHydration:
		var manifest MatchingRecordingHydrationWaitManifest
		if err := json.Unmarshal(phase.Output, &manifest); err != nil {
			return wait, err
		}
		wait.Deadline = manifest.RecordingHydrationDeadline
		// The first wake can be waiting on the target or release graph.
		// Keep the manifest until a live read can decide which cards are missing.
		if manifest.RecordingLookups != nil && len(*manifest.RecordingLookups) != 0 {
			wait.RecordingWave = &phase.Revision
		}
	case MatchingAcquisitionCurrentArtistCalculation:
		if err := json.Unmarshal(phase.Output, &wait); err != nil {
			return wait, err
		}
	}
	return wait, nil
}

type artistReconsideration uint8

const (
	artistDispatch artistReconsideration = iota
	artistPreScore
	artistPostScore
)

func artistDisplacementReason(cause error) string {
	switch {
	case currentArtistInputIncomplete(cause):
		return "dependency_pending"
	case deliverydiagnostic.HasInputChange(cause):
		return "inputs_changed"
	default:
		return "reason_unknown"
	}
}

func reconsiderCurrentArtistDelivery(
	runID uuid.UUID, selection currentArtistSelection, wait currentArtistWait, now time.Time, origin artistReconsideration, cause error,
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
	// Both compute handoffs wake the dispatcher immediately. Only a result
	// displaced after scoring spends the displacement budget.
	if origin == artistPostScore {
		if wait.InputDisplacements >= currentArtistMaxInputDisplacements {
			return currentArtistTransition{
				state: "failed", failure: "Current matching inputs kept changing. Retry to evaluate them again.",
				facts: deliverydiagnostic.Facts{Reason: artistDisplacementReason(cause), RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs},
			}
		}
		wait.InputDisplacements++
	}
	next := now
	if origin == artistDispatch {
		next = now.Add(time.Minute)
		if next.After(*wait.Deadline) {
			next = *wait.Deadline
		}
	}
	transition := currentArtistTransition{
		state: "waiting_provider", stage: "waiting_provider", job: MatchingEvaluationWakeArgs{OperationID: runID},
		opts: &river.InsertOpts{Queue: MatchingLocalQueue, ScheduledAt: next},
	}
	if firstWait || origin != artistDispatch {
		transition.phase, transition.selection = &wait, selection
	}
	return transition
}

func failCurrentArtistDelivery(ctx context.Context, tx bun.Tx, operation *Operation, jobID int64, safeMessage string) error {
	now := time.Now().UTC()
	if err := consumeCurrentArtistDelivery(ctx, tx, operation, jobID, now); err != nil {
		return err
	}
	if _, err := artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state='failed',active_river_job_id=NULL,
		active_river_attempt=NULL,active_execution_epoch=NULL,updated_at=? WHERE id=?`, now, operation.ID).Exec(ctx); err != nil {
		return fmt.Errorf("fail current artist run: %w", err)
	}
	operation.State, operation.Stage, operation.SafeError, operation.FinishedAt, operation.UpdatedAt = "failed", "failed", &safeMessage, &now, now
	if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "updated_at").WherePK()); err != nil {
		return fmt.Errorf("fail current artist operation: %w", err)
	}
	return nil
}

func consumeCurrentArtistDelivery(ctx context.Context, tx bun.Tx, operation *Operation, jobID int64, now time.Time) error {
	result, err := artistSearchWrite(tx, artistSearchRunChildMutation, `UPDATE matching_delivery SET consumed_at=?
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
