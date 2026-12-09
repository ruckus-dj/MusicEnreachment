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

type CurrentFallbackCalculationDelivery struct {
	Attempt    int
	JobID      int64
	Revision   int64
	Claim      MatchingDeliveryClaim
	RetryFresh bool
}

const currentFallbackRetryFreshStage = "retry:current_fallback_prerequisites"

// CurrentFallbackCalculationJobArgs identifies only the operation. Scoring
// inputs and result order must be read at the calculation's own start.
type CurrentFallbackCalculationJobArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (CurrentFallbackCalculationJobArgs) Kind() string { return "matching_fallback_calculation_v1" }

func (CurrentFallbackCalculationJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MatchingLocalQueue}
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
	kind, phase := (MatchingEvaluationWakeArgs{}).Kind(), MatchingAcquisitionCurrentFallbackWait
	if scoring {
		kind, phase = (CurrentFallbackCalculationJobArgs{}).Kind(), MatchingAcquisitionCurrentFallbackCalculation
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		op, run, err := repository.lockCurrentArtistRoute(ctx, tx, runID, jobID, kind, riverAttempt, false, !scoring)
		if err != nil || op == nil {
			return err
		}
		if run.ActiveRiverAttempt != nil && *run.ActiveRiverAttempt >= riverAttempt {
			return nil
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, runID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && route.Phase != phase {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim current fallback route: %w", err)
		}
		claim := MatchingDeliveryClaim{ExecutionEpoch: run.ExecutionEpoch + 1, RiverAttempt: riverAttempt}
		now := time.Now().UTC()
		if old := *run.CurrentRiverJobID; old != jobID {
			if err := consumeCurrentArtistDelivery(ctx, tx, op, old, now); err != nil {
				return err
			}
		}
		if _, err := tx.NewRaw(`UPDATE matching_run SET state='running',execution_epoch=?,current_river_job_id=?,active_river_job_id=?,
			active_river_attempt=?,active_execution_epoch=?,updated_at=? WHERE id=?`,
			claim.ExecutionEpoch, jobID, jobID, riverAttempt, claim.ExecutionEpoch, now, runID).Exec(ctx); err != nil {
			return fmt.Errorf("claim current fallback run: %w", err)
		}
		op.State, op.UpdatedAt, op.RiverJobID = "running", now, &jobID
		if op.StartedAt == nil {
			op.StartedAt = &now
		}
		if _, err := tx.NewUpdate().Model(op).Column("state", "started_at", "updated_at", "river_job_id").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("claim current fallback operation: %w", err)
		}
		delivery = &CurrentFallbackCalculationDelivery{Attempt: op.Attempt, Claim: claim, JobID: jobID, Revision: route.Revision,
			RetryFresh: !scoring && op.Stage == currentFallbackRetryFreshStage}
		return nil
	})
	return delivery, err
}

// DispatchCurrentFallbackCalculationForDelivery consumes an acquisition
// delivery and registers one scoring job atomically, only when current facts
// are ready. Neither child status nor receipt provenance authorizes dispatch.
func (repository *SetupManagerRepository) DispatchCurrentFallbackCalculationForDelivery(
	ctx context.Context, client RiverInserter, runID uuid.UUID, delivery CurrentFallbackCalculationDelivery, ready CurrentFallbackCalculationStart,
) (bool, error) {
	if client == nil || runID == uuid.Nil || delivery.Attempt < 1 || delivery.JobID < 1 || delivery.Claim.ExecutionEpoch < 1 ||
		delivery.Claim.RiverAttempt < 1 || delivery.Revision != ready.Revision {
		return false, errors.New("dispatch current fallback calculation: invalid delivery")
	}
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
		// Keep the target and current provider scope locks through admission.
		// The detached input is deliberately discarded; the scorer rereads it.
		live, inputErr := readCurrentFallbackCalculationForCommitTx(ctx, tx, runID, ready)
		generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, route.GroupID)
		if err != nil {
			return err
		}
		op, run, err := repository.lockCurrentArtistRoute(ctx, tx, runID, delivery.JobID, (MatchingEvaluationWakeArgs{}).Kind(), delivery.Claim.RiverAttempt, false, false)
		if err != nil || op == nil {
			return err
		}
		if op.Attempt != delivery.Attempt || !currentArtistClaimMatches(run, delivery.JobID, delivery.Claim) {
			return nil
		}
		if !generation.Owned {
			return ErrIncomingMatchConflict
		}
		if inputErr != nil {
			return inputErr
		}
		if !currentFallbackInputsEqual(ready.CurrentFallbackCalculationInput, live) {
			return ErrCurrentFallbackCalculationInputsChanged
		}
		var selection currentFallbackSelection
		if err := json.Unmarshal(route.PhaseInput, &selection); err != nil {
			return fmt.Errorf("dispatch current fallback calculation: decode selection: %w", err)
		}
		if err := appendCurrentFallbackPhase(ctx, tx, runID, route, MatchingAcquisitionCurrentFallbackCalculation, selection, nil); err != nil {
			return err
		}
		if err := replaceCurrentArtistDelivery(ctx, tx, client, op, delivery.JobID, CurrentFallbackCalculationJobArgs{OperationID: runID},
			nil, "queued", MatchingAcquisitionCurrentFallbackCalculation, time.Now().UTC()); err != nil {
			return err
		}
		changed = true
		return nil
	})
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
