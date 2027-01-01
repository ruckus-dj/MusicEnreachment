package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

const (
	MatchingAcquisitionCurrentFallbackCalculation = "fallback_current_calculation"
	MatchingAcquisitionCurrentFallbackWait        = "fallback_current_wait"
)

// FallbackScoreKey projects the locked, complete universe without scoring.
type FallbackScoreKey func(context.Context, CurrentFallbackCalculationInput) (string, error)

type CurrentFallbackCalculationDelivery struct {
	RecheckKey   FallbackScoreKey                 `json:"-"`
	BlockedKey   string                           `json:"-"`
	BlockedStart *CurrentFallbackCalculationStart `json:"-"`
	Attempt      int
	JobID        int64
	Revision     int64
	Claim        MatchingDeliveryClaim
	Scored       *ArtistScoreDecision `json:"-"`
	RetryFresh   bool
	Deadline     time.Time
}

const currentFallbackRetryFreshStage = "retry:current_fallback_prerequisites"

// CurrentFallbackCalculationJobArgs identifies only the operation. Scoring
// inputs and result order must be read at the calculation's own start.
type CurrentFallbackCalculationJobArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (CurrentFallbackCalculationJobArgs) Kind() string { return "matching_fallback_calculation_v1" }

func (CurrentFallbackCalculationJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MatchingLocalQueue, MaxAttempts: 1}
}

func (repository *SetupManagerRepository) ClaimCurrentFallbackWake(ctx context.Context, runID uuid.UUID, jobID int64, riverAttempt int) (bool, *CurrentFallbackCalculationDelivery, error) {
	var phase string
	if err := repository.db.NewRaw(`SELECT current_phase FROM matching_acquisition WHERE run_id=?`, runID).Scan(ctx, &phase); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil, nil
		}
		return false, nil, err
	}
	if phase == MatchingAcquisitionCurrentFallbackCalculation {
		return true, nil, nil // A provider wake must never take over active compute.
	}
	if phase != MatchingAcquisitionCurrentFallbackWait {
		return false, nil, nil
	}
	claim, err := repository.claimCurrentFallbackDelivery(ctx, runID, jobID, riverAttempt, false)
	return true, claim, err
}

func (repository *SetupManagerRepository) ClaimCurrentFallbackCalculationDelivery(ctx context.Context, runID uuid.UUID, jobID int64, riverAttempt int) (*CurrentFallbackCalculationDelivery, error) {
	return repository.claimCurrentFallbackDelivery(ctx, runID, jobID, riverAttempt, true)
}

func (repository *SetupManagerRepository) claimCurrentFallbackDelivery(ctx context.Context, runID uuid.UUID, jobID int64, riverAttempt int, scoring bool) (*CurrentFallbackCalculationDelivery, error) {
	var delivery *CurrentFallbackCalculationDelivery
	phase := MatchingAcquisitionCurrentFallbackWait
	if scoring {
		phase = MatchingAcquisitionCurrentFallbackCalculation
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		observed, err := observeCurrentClaim(ctx, tx, runID, jobID, currentFallbackDeliveryKind(phase), riverAttempt, !scoring)
		if err != nil || observed == nil {
			return err
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && route.Phase != phase {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim current fallback route: %w", err)
		}
		claim, err := observed.claim(ctx, tx, route.Phase, route.Revision)
		if err != nil {
			return err
		}
		delivery = &CurrentFallbackCalculationDelivery{Attempt: observed.attempt, Claim: claim, JobID: jobID, Revision: route.Revision,
			RetryFresh: !scoring && observed.stage == currentFallbackRetryFreshStage}
		if observed.startedAt != nil {
			delivery.Deadline = observed.startedAt.Add(matchingRecordingHydrationTimeout)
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

func currentFallbackDeliveryKind(phase string) string {
	switch phase {
	case MatchingAcquisitionCurrentFallbackWait:
		return (MatchingEvaluationWakeArgs{}).Kind()
	case MatchingAcquisitionCurrentFallbackCalculation:
		return (CurrentFallbackCalculationJobArgs{}).Kind()
	default:
		return ""
	}
}

func observeCurrentFallbackDeliveryOwner(
	ctx context.Context, tx bun.Tx, runID uuid.UUID, delivery CurrentFallbackCalculationDelivery, route currentFallbackCalculationRoute,
) (*currentArtistRoute, error) {
	kind := currentFallbackDeliveryKind(route.Phase)
	if kind == "" || route.Revision != delivery.Revision {
		return nil, nil
	}
	owner, err := observeCurrentArtistRoute(ctx, tx, runID, currentArtistDispatch{
		JobID: delivery.JobID, RiverAttempt: delivery.Claim.RiverAttempt, Attempt: delivery.Attempt, Claim: &delivery.Claim,
		FallbackWake: route.Phase == MatchingAcquisitionCurrentFallbackWait && !delivery.Claim.RecordingDeadline.IsZero(),
	}, kind)
	if err != nil || owner == nil {
		return owner, err
	}
	// Unlike legacy artist hydration, every fallback claim stamps its
	// registration. A running wake alone is not proof of the claimed start.
	if owner.incoming.epoch == nil {
		return nil, nil
	}
	owner.cursor = currentMatchingCursor{phase: route.Phase, revision: route.Revision}
	owner.decision = route.decision
	owner.retryWake = false
	return owner, nil
}

// DispatchCurrentFallbackCalculationForDelivery consumes an acquisition
// delivery and registers one scoring job atomically for an exhausted plan.
// Neither child status nor receipt provenance authorizes dispatch.
func (repository *SetupManagerRepository) DispatchCurrentFallbackCalculationForDelivery(
	ctx context.Context, client RiverInserter, runID uuid.UUID, delivery CurrentFallbackCalculationDelivery, ready CurrentFallbackCalculationStart,
) (bool, error) {
	if client == nil || runID == uuid.Nil || delivery.Attempt < 1 || delivery.JobID < 1 || delivery.Claim.ExecutionEpoch < 1 ||
		delivery.Claim.RiverAttempt < 1 || delivery.Revision != ready.Revision {
		return false, errors.New("dispatch current fallback calculation: invalid delivery")
	}
	var observation fallbackObservation
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("dispatch current fallback calculation: lock output gate: %w", err)
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (route.Revision != delivery.Revision || route.Phase != MatchingAcquisitionCurrentFallbackWait) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("dispatch current fallback calculation: read acquisition route: %w", err)
		}
		owner, err := observeCurrentFallbackDeliveryOwner(ctx, tx, runID, delivery, route)
		if err != nil || owner == nil {
			return err
		}
		// Keep the target and current provider scope locks through admission.
		// The detached input is deliberately discarded; the scorer rereads it.
		live, inputErr := readCurrentFallbackCalculationForCommitTx(ctx, tx, runID, ready)
		generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, route.GroupID)
		if err != nil {
			return err
		}
		if !generation.Owned || generation.Superseded || route.obsoleteDecision(generation) {
			return ErrIncomingMatchConflict
		}
		if inputErr != nil {
			return inputErr
		}
		if !live.Exhausted || !currentFallbackInputsEqual(ready.CurrentFallbackCalculationInput, live) {
			return ErrCurrentFallbackCalculationInputsChanged
		}
		if fallbackWindowClosed(owner.operation) {
			return CurrentFallbackProviderFailure{RetryWindowExpired: true}
		}
		next, err := currentFallbackScoringTransition(ctx, runID, route, live, delivery.RecheckKey)
		if err != nil {
			return err
		}
		observation.transition(owner.operation, next)
		err = owner.transition(ctx, tx, client, next, time.Now().UTC())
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

func currentFallbackInputsEqual(a, b CurrentFallbackCalculationInput) bool {
	if a.Target.Witness.TargetSHA256 != b.Target.Witness.TargetSHA256 || a.Target.AuthorityRevision != b.Target.AuthorityRevision ||
		a.Target.Projection.Source != b.Target.Projection.Source || a.PlanSHA256 != b.PlanSHA256 || len(a.Stages) != len(b.Stages) {
		return false
	}
	for i := range a.Stages {
		if !reflect.DeepEqual(a.Stages[i].Witness, b.Stages[i].Witness) {
			return false
		}
	}
	return true
}

func currentFallbackScoringTransition(ctx context.Context, runID uuid.UUID, route currentFallbackCalculationRoute,
	live CurrentFallbackCalculationInput, recheck FallbackScoreKey,
) (currentArtistTransition, error) {
	var selection currentFallbackSelection
	if err := json.Unmarshal(route.PhaseInput, &selection); err != nil {
		return currentArtistTransition{}, fmt.Errorf("dispatch current fallback calculation: decode selection: %w", err)
	}
	next := currentArtistTransition{
		state: "queued", stage: MatchingAcquisitionCurrentFallbackCalculation,
		job: CurrentFallbackCalculationJobArgs{OperationID: runID},
		advanceCursor: func(ctx context.Context, tx bun.Tx) error {
			return appendCurrentFallbackPhase(ctx, tx, runID, route, MatchingAcquisitionCurrentFallbackCalculation, selection, nil)
		},
	}
	// A detached calculation can observe a temporary different threshold.
	// Retire its old key only at redispatch against the locked universe.
	if route.decision != nil {
		if recheck == nil {
			return currentArtistTransition{}, errors.New("missing fallback redispatch projection")
		}
		key, err := recheck(ctx, live)
		if err != nil {
			return currentArtistTransition{}, err
		}
		if !validSHA256(key) {
			return currentArtistTransition{}, ErrCurrentFallbackCalculationInputsChanged
		}
		next.discard = key != route.decision.Key
	}
	return next, nil
}
