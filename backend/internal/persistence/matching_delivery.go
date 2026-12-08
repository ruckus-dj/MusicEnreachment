package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type MatchingDeliveryClaim struct {
	ExecutionEpoch int64
	RiverAttempt   int
}

type MatchingDeliveryClaimOutcome int

const (
	MatchingDeliveryNotClaimed MatchingDeliveryClaimOutcome = iota
	MatchingDeliveryClaimed
	MatchingDeliveryBusy
	MatchingDeliveryGroupingDirty
	MatchingDeliveryObsolete
)

// ClaimMatchingDelivery claims a registered running River delivery, or settles
// it without calculation if its immutable automatic target is obsolete.
// Active work is fenced by the durable run epoch, never by elapsed wall-clock time.
func (repository *SetupManagerRepository) ClaimMatchingDelivery(ctx context.Context, operationID uuid.UUID, attempt int, riverJobID int64, riverAttempt int) (MatchingDeliveryClaim, MatchingDeliveryClaimOutcome, error) {
	var claim MatchingDeliveryClaim
	outcome := MatchingDeliveryNotClaimed
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var runPlan struct {
			SourceID     uuid.UUID  `bun:"provider_source_id"`
			Identity     string     `bun:"provider_configuration_identity"`
			FenceVersion int        `bun:"fence_version"`
			QuiescedAt   *time.Time `bun:"quiesced_at"`
		}
		if err := tx.NewRaw(`SELECT provider_source_id, provider_configuration_identity, fence_version, quiesced_at FROM matching_run WHERE id=?`, operationID).Scan(ctx, &runPlan); err != nil {
			return fmt.Errorf("claim matching delivery: read run: %w", err)
		}
		if runPlan.QuiescedAt != nil {
			return nil
		}
		if runPlan.FenceVersion == 2 {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return fmt.Errorf("claim matching delivery: lock output admission gate: %w", err)
			}
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return fmt.Errorf("claim matching delivery: lock source mutation gate: %w", err)
		}
		// Provider configuration follows the source mutation gate everywhere
		// that a matching delivery captures provider-source identity.
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("claim matching delivery: lock provider configuration: %w", err)
		}
		var sourceIdentity string
		if err := tx.NewRaw(`SELECT configuration_identity FROM provider_source WHERE id=? FOR SHARE`, runPlan.SourceID).Scan(ctx, &sourceIdentity); err != nil {
			return fmt.Errorf("claim matching delivery: lock provider source: %w", err)
		}
		if runPlan.FenceVersion == 1 && sourceIdentity != runPlan.Identity {
			return nil
		}
		var lockedGroups []uuid.UUID
		if err := tx.NewRaw(`SELECT generation.group_id FROM incoming_matching_generation generation
			JOIN matching_run_target target ON target.group_id=generation.group_id AND target.run_id=?
			JOIN incoming_group current_group ON current_group.id=target.group_id
			ORDER BY generation.group_id FOR UPDATE OF generation, current_group`, operationID).Scan(ctx, &lockedGroups); err != nil {
			return fmt.Errorf("claim matching delivery: lock target groups and generations: %w", err)
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("claim matching delivery: read provider configuration: %w", err)
		}
		if runPlan.FenceVersion == 1 && identity != runPlan.Identity {
			return nil
		}
		var stale bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM matching_run_target target
			LEFT JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
			LEFT JOIN incoming_group current_group ON current_group.id=target.group_id
			WHERE target.run_id=? AND (generation.current_run_id IS DISTINCT FROM target.run_id OR
				generation.high_water IS DISTINCT FROM target.target_generation OR
				current_group.revision IS DISTINCT FROM target.captured_group_revision)
		)`, operationID).Scan(ctx, &stale); err != nil {
			return fmt.Errorf("claim matching delivery: validate target generations: %w", err)
		}
		if runPlan.FenceVersion == 1 && stale {
			return nil
		}
		var river struct {
			State   string `bun:"state"`
			Attempt int    `bun:"attempt"`
		}
		if err := tx.NewRaw(`SELECT state, attempt FROM river_job WHERE id=? FOR UPDATE`, riverJobID).Scan(ctx, &river); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim matching delivery: lock River job: %w", err)
		}
		if river.State != "running" || riverAttempt < 1 || river.Attempt != riverAttempt {
			return nil
		}
		var registered bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_delivery WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL)`, operationID, riverJobID, attempt).Scan(ctx, &registered); err != nil {
			return fmt.Errorf("claim matching delivery: validate registration: %w", err)
		}
		if !registered {
			return nil
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if operation.Kind != "matching_evaluation_v1" || operation.Attempt != attempt || (operation.State != "queued" && operation.State != "running") {
			return nil
		}
		var run matchingClaimRun
		if err := tx.NewRaw(`SELECT state, execution_epoch, active_river_job_id, active_river_attempt,current_river_job_id,quiesced_at
					FROM matching_run WHERE id=? FOR UPDATE`, operationID).Scan(ctx, &run); err != nil {
			return fmt.Errorf("claim matching delivery: lock run: %w", err)
		}
		if run.QuiescedAt != nil {
			return nil
		}
		if run.State != "queued" && run.State != "running" && run.State != "waiting_provider" {
			return nil
		}
		var acquisitionPhase string
		if err := tx.NewRaw(`SELECT current_phase FROM matching_acquisition WHERE run_id=?`, operationID).Scan(ctx, &acquisitionPhase); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("claim matching delivery: read acquisition phase: %w", err)
		}
		if acquisitionPhase == MatchingAcquisitionFallbackEvaluationSealed &&
			(run.CurrentRiverJobID == nil || *run.CurrentRiverJobID != riverJobID) {
			return nil
		}
		if run.ActiveRiverJobID != nil && run.ActiveRiverAttempt != nil {
			var activeState string
			var activeAttempt int
			err := tx.NewRaw(`SELECT state, attempt FROM river_job WHERE id=?`, *run.ActiveRiverJobID).Scan(ctx, &activeState, &activeAttempt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("claim matching delivery: read active execution: %w", err)
			}
			if err == nil && activeState == "running" && activeAttempt == *run.ActiveRiverAttempt {
				outcome = MatchingDeliveryBusy
				return nil
			}
		}
		switch runPlan.FenceVersion {
		case 1:
			var dirty bool
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM incoming_grouping_state WHERE singleton=true AND needs_refresh=true
			)`).Scan(ctx, &dirty); err != nil {
				return fmt.Errorf("claim matching delivery: check grouping freshness: %w", err)
			}
			if dirty {
				outcome = MatchingDeliveryGroupingDirty
				return nil
			}
		case 2:
			fenceErr := validateMatchingRunFence(ctx, tx, operationID, runPlan.FenceVersion)
			switch {
			case errors.Is(fenceErr, ErrMatchingTargetNeedsRefresh):
				outcome = MatchingDeliveryGroupingDirty
				return nil
			case fenceErr != nil && !errors.Is(fenceErr, ErrIncomingMatchConflict):
				return fenceErr
			}
			if stale || fenceErr != nil || identity != runPlan.Identity || sourceIdentity != runPlan.Identity {
				// Provider wakes can claim after the previous registration is consumed.
				// A second registration must not retire an outstanding current owner.
				if run.CurrentRiverJobID != nil && *run.CurrentRiverJobID != riverJobID {
					var pending bool
					if err := tx.NewRaw(`SELECT EXISTS (
						SELECT 1 FROM matching_delivery delivery JOIN river_job job ON job.id=delivery.river_job_id
						WHERE delivery.run_id=? AND delivery.river_job_id=? AND delivery.operation_attempt=?
							AND delivery.consumed_at IS NULL
							AND job.state IN ('available','pending','running','retryable','scheduled')
					)`, operationID, *run.CurrentRiverJobID, attempt).Scan(ctx, &pending); err != nil {
						return fmt.Errorf("claim matching delivery: check outstanding current delivery: %w", err)
					}
					if pending {
						return nil
					}
				}
				if err := followUpObsoleteMatchingDelivery(ctx, tx, operationID); err != nil {
					return err
				}
				if err := settleMatchingEvaluationDelivery(ctx, tx, operation, riverJobID, run.ExecutionEpoch, "stale"); err != nil {
					return err
				}
				outcome = MatchingDeliveryObsolete
				return nil
			}
		default:
			return fmt.Errorf("claim matching delivery: unsupported fence version %d", runPlan.FenceVersion)
		}
		now := time.Now().UTC()
		claim.ExecutionEpoch = run.ExecutionEpoch + 1
		claim.RiverAttempt = riverAttempt
		if _, err := tx.NewRaw(`UPDATE matching_run SET state='running', execution_epoch=?, current_river_job_id=?,
			active_river_job_id=?, active_river_attempt=?, active_execution_epoch=?, updated_at=? WHERE id=?`, claim.ExecutionEpoch, riverJobID, riverJobID, river.Attempt, claim.ExecutionEpoch, now, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("claim matching delivery: update run claim: %w", err)
		}
		operation.State, operation.RiverJobID, operation.UpdatedAt = "running", &riverJobID, now
		if operation.StartedAt == nil {
			operation.StartedAt = &now
		}
		if _, err := tx.NewUpdate().Model(operation).Column("state", "river_job_id", "started_at", "updated_at").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("claim matching delivery: update operation: %w", err)
		}
		outcome = MatchingDeliveryClaimed
		return nil
	})
	return claim, outcome, err
}

// followUpObsoleteMatchingDelivery runs with the source mutation gate and the
// current group's generation locked. Only uncovered eligible work needs a new
// generation; the scan can follow an existing newer request without changing it.
func followUpObsoleteMatchingDelivery(ctx context.Context, tx bun.Tx, runID uuid.UUID) error {
	var target struct {
		GroupID      uuid.UUID  `bun:"group_id"`
		Admitted     *int64     `bun:"reconciliation_generation"`
		Requested    int64      `bun:"requested_generation"`
		Reconciled   int64      `bun:"reconciled_generation"`
		CurrentRunID *uuid.UUID `bun:"current_run_id"`
		Mode         string     `bun:"mode"`
	}
	if err := tx.NewRaw(`SELECT target.group_id,target.reconciliation_generation,
			generation.requested_generation,generation.reconciled_generation,generation.current_run_id,
			COALESCE(authority.mode,'automatic') AS mode
		FROM matching_run_target target
		JOIN incoming_group groups ON groups.id=target.group_id
		JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=target.group_id
		WHERE target.run_id=?`, runID).Scan(ctx, &target); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("settle obsolete matching delivery: read current target: %w", err)
	}
	if target.Mode != "automatic" {
		return nil
	}
	activity, err := ReadIncomingMembershipActivity(ctx, tx, target.GroupID)
	if err != nil {
		return err
	}
	if len(activity.ActiveReady) == 0 || len(activity.ActiveReady) != len(activity.ActiveMembers) {
		return nil
	}
	var admitted int64
	if target.Admitted != nil {
		admitted = *target.Admitted
	}
	// A replacement may already have completed before this newer request.
	// The scan needs to follow the pending request, not just that run.
	if target.Requested > admitted && target.Requested > target.Reconciled {
		return recordScanPipelineMatchingFollowup(ctx, tx, runID, target.GroupID)
	}
	if target.CurrentRunID != nil && *target.CurrentRunID != runID {
		return recordScanPipelineMatchingReplacement(ctx, tx, runID, *target.CurrentRunID, target.GroupID, admitted)
	}
	return requestFrozenMatchingRefresh(ctx, tx, runID, target.GroupID)
}

type matchingClaimRun struct {
	State              string     `bun:"state"`
	ExecutionEpoch     int64      `bun:"execution_epoch"`
	ActiveRiverJobID   *int64     `bun:"active_river_job_id"`
	ActiveRiverAttempt *int       `bun:"active_river_attempt"`
	CurrentRiverJobID  *int64     `bun:"current_river_job_id"`
	QuiescedAt         *time.Time `bun:"quiesced_at"`
}

// IsMatchingDeliveryCurrent checks whether an acquisition call still belongs to
// the active, unconsumed River delivery. It is intentionally read-only; the
// eventual write remains protected by its transactional delivery fence.
func (repository *SetupManagerRepository) IsMatchingDeliveryCurrent(ctx context.Context, operationID uuid.UUID, attempt int, riverJobID int64, claim MatchingDeliveryClaim) (bool, error) {
	var current bool
	err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1
		FROM matching_run run
		JOIN operation ON operation.id=run.id
		JOIN matching_delivery delivery ON delivery.run_id=run.id
		JOIN river_job ON river_job.id=delivery.river_job_id
		WHERE run.id=? AND run.state='running'
			AND run.execution_epoch=? AND run.active_execution_epoch=?
			AND run.current_river_job_id=? AND run.active_river_job_id=? AND run.active_river_attempt=?
			AND operation.kind='matching_evaluation_v1' AND operation.state='running'
			AND operation.attempt=? AND operation.river_job_id=?
			AND delivery.operation_attempt=? AND delivery.river_job_id=? AND delivery.consumed_at IS NULL
			AND river_job.state='running' AND river_job.attempt=?
	)`, operationID, claim.ExecutionEpoch, claim.ExecutionEpoch, riverJobID, riverJobID, claim.RiverAttempt,
		attempt, riverJobID, attempt, riverJobID, claim.RiverAttempt).Scan(ctx, &current)
	if err != nil {
		return false, fmt.Errorf("check matching delivery: %w", err)
	}
	return current, nil
}

// ReleaseMatchingDeliveryClaim releases only the exact active owner, leaving the
// registered delivery in place for a snoozed River job to reclaim.
func (repository *SetupManagerRepository) ReleaseMatchingDeliveryClaim(ctx context.Context, operationID uuid.UUID, attempt int, riverJobID int64, claim MatchingDeliveryClaim) (bool, error) {
	result, err := repository.db.NewRaw(`UPDATE matching_run AS run
		SET active_river_job_id=NULL, active_river_attempt=NULL, active_execution_epoch=NULL
		WHERE run.id=? AND run.state='running' AND run.execution_epoch=? AND run.active_execution_epoch=?
			AND run.current_river_job_id=? AND run.active_river_job_id=? AND run.active_river_attempt=?
			AND EXISTS (
				SELECT 1 FROM operation
				JOIN matching_delivery delivery ON delivery.run_id=operation.id
				JOIN river_job ON river_job.id=delivery.river_job_id
				WHERE operation.id=run.id AND operation.kind='matching_evaluation_v1'
					AND operation.state='running' AND operation.attempt=? AND operation.river_job_id=?
					AND delivery.operation_attempt=? AND delivery.river_job_id=? AND delivery.consumed_at IS NULL
					AND river_job.state='running' AND river_job.attempt=?
			)`, operationID, claim.ExecutionEpoch, claim.ExecutionEpoch, riverJobID, riverJobID, claim.RiverAttempt,
		attempt, riverJobID, attempt, riverJobID, claim.RiverAttempt).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("release matching delivery claim: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("release matching delivery claim: %w", err)
	}
	return count == 1, nil
}

// ConsumePendingMatchingDelivery turns a claimed delivery into a durable wait
// when dependencies remain. Provider settlement always inserts its wake in the
// same transaction, so a wake racing this check remains independently claimable.
func (repository *SetupManagerRepository) ConsumePendingMatchingDelivery(ctx context.Context, operationID uuid.UUID, operationAttempt int, riverJobID int64, claim MatchingDeliveryClaim) (bool, error) {
	consumed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		operation, err := repository.GetOperationForUpdate(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if operation.Kind != "matching_evaluation_v1" || operation.Attempt != operationAttempt || operation.State != "running" || operation.RiverJobID == nil || *operation.RiverJobID != riverJobID {
			return nil
		}
		var run matchingClaimRun
		if err := tx.NewRaw(`SELECT state, execution_epoch, active_river_job_id, active_river_attempt FROM matching_run WHERE id=? FOR NO KEY UPDATE`, operationID).Scan(ctx, &run); err != nil {
			return fmt.Errorf("consume pending matching delivery: lock run: %w", err)
		}
		if run.State != "running" || run.ExecutionEpoch != claim.ExecutionEpoch || run.ActiveRiverJobID == nil || *run.ActiveRiverJobID != riverJobID || run.ActiveRiverAttempt == nil || *run.ActiveRiverAttempt != claim.RiverAttempt {
			return nil
		}
		var pending int
		if err := tx.NewRaw(`SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=? AND terminal_outcome IS NULL`, operationID).Scan(ctx, &pending); err != nil {
			return fmt.Errorf("consume pending matching delivery: check dependencies: %w", err)
		}
		if pending == 0 {
			return nil
		}
		now := time.Now().UTC()
		result, err := tx.NewRaw(`UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND consumed_at IS NULL`, now, operationID, riverJobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("consume pending matching delivery: consume registration: %w", err)
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("consume pending matching delivery: delivery is no longer registered")
		}
		if _, err := tx.NewRaw(`UPDATE matching_run SET state='waiting_provider', active_river_job_id=NULL, active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=? WHERE id=? AND execution_epoch=?`, now, operationID, claim.ExecutionEpoch).Exec(ctx); err != nil {
			return fmt.Errorf("consume pending matching delivery: park run: %w", err)
		}
		operation.Stage, operation.UpdatedAt = "waiting_provider", now
		if _, err := tx.NewUpdate().Model(operation).Column("stage", "updated_at").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("consume pending matching delivery: park operation: %w", err)
		}
		consumed = true
		return nil
	})
	return consumed, err
}

// StaleArtistMatchingFailure is the typed stale-evaluation failure reported by
// the sealed artist layout path. It requests a fresh automatic generation; it is
// never evidence of a MusicBrainz outage and never creates Local fallback
// authority.
type StaleArtistMatchingFailure struct {
	SafeMessage string
}

// FailMatchingDelivery marks an invalid admitted plan failed only while this
// River attempt still owns the matching execution fence.
func (repository *SetupManagerRepository) FailMatchingDelivery(ctx context.Context, operationID uuid.UUID, operationAttempt int, riverJobID int64, claim MatchingDeliveryClaim, safeMessage string) (bool, error) {
	if safeMessage == "" {
		return false, fmt.Errorf("fail matching delivery: safe message is required")
	}
	return repository.failMatchingDelivery(ctx, operationID, operationAttempt, riverJobID, claim, safeMessage, false)
}

// RefreshStaleArtistMatchingDelivery marks a stale sealed artist evaluation
// failed under the same execution fence and, only while the run's admission
// generation is still the latest request, issues a fresh reconciliation
// generation. It never turns a stale decision into outage evidence.
func (repository *SetupManagerRepository) RefreshStaleArtistMatchingDelivery(ctx context.Context, operationID uuid.UUID, operationAttempt int, riverJobID int64, claim MatchingDeliveryClaim, failure StaleArtistMatchingFailure) (bool, error) {
	if failure.SafeMessage == "" {
		return false, fmt.Errorf("refresh stale artist matching delivery: safe message is required")
	}
	return repository.failMatchingDelivery(ctx, operationID, operationAttempt, riverJobID, claim, failure.SafeMessage, true)
}

func (repository *SetupManagerRepository) failMatchingDelivery(ctx context.Context, operationID uuid.UUID, operationAttempt int, riverJobID int64, claim MatchingDeliveryClaim, safeMessage string, refreshArtist bool) (bool, error) {
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var runPlan struct {
			SourceID     uuid.UUID `bun:"provider_source_id"`
			Identity     string    `bun:"provider_configuration_identity"`
			FenceVersion int       `bun:"fence_version"`
		}
		if err := tx.NewRaw(`SELECT provider_source_id, provider_configuration_identity, fence_version FROM matching_run WHERE id=?`, operationID).Scan(ctx, &runPlan); err != nil {
			return fmt.Errorf("fail matching delivery: read run identity: %w", err)
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return fmt.Errorf("fail matching delivery: lock source mutation gate: %w", err)
		}
		// Provider configuration follows the source mutation gate everywhere
		// that a matching delivery captures provider-source identity.
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("fail matching delivery: lock provider configuration: %w", err)
		}
		var sourceIdentity string
		if err := tx.NewRaw(`SELECT configuration_identity FROM provider_source WHERE id=? FOR SHARE`, runPlan.SourceID).Scan(ctx, &sourceIdentity); err != nil {
			return fmt.Errorf("fail matching delivery: lock provider source: %w", err)
		}
		if sourceIdentity != runPlan.Identity {
			return nil
		}
		var lockedGroups []uuid.UUID
		if err := tx.NewRaw(`SELECT generation.group_id FROM incoming_matching_generation generation
			JOIN matching_run_target target ON target.group_id=generation.group_id AND target.run_id=?
			JOIN incoming_group current_group ON current_group.id=target.group_id
			ORDER BY generation.group_id FOR UPDATE OF generation, current_group`, operationID).Scan(ctx, &lockedGroups); err != nil {
			return fmt.Errorf("fail matching delivery: lock target groups and generations: %w", err)
		}
		var configurationIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &configurationIdentity); err != nil {
			return fmt.Errorf("fail matching delivery: read provider configuration: %w", err)
		}
		if configurationIdentity != runPlan.Identity {
			return nil
		}
		var river struct {
			State   string `bun:"state"`
			Attempt int    `bun:"attempt"`
		}
		if err := tx.NewRaw(`SELECT state, attempt FROM river_job WHERE id=? FOR UPDATE`, riverJobID).Scan(ctx, &river); err != nil {
			return fmt.Errorf("fail matching delivery: lock River job: %w", err)
		}
		if river.State != "running" || river.Attempt != claim.RiverAttempt {
			return nil
		}
		var targets []struct {
			GroupID                  uuid.UUID  `bun:"group_id"`
			HighWater                int64      `bun:"high_water"`
			CurrentRunID             *uuid.UUID `bun:"current_run_id"`
			TargetGeneration         int64      `bun:"target_generation"`
			CurrentRevision          *string    `bun:"current_revision"`
			CapturedRevision         string     `bun:"captured_group_revision"`
			ReconciliationGeneration *int64     `bun:"reconciliation_generation"`
			RequestedGeneration      int64      `bun:"requested_generation"`
		}
		if err := tx.NewRaw(`SELECT generation.group_id, generation.high_water, generation.current_run_id,
			generation.requested_generation,
			target.target_generation, target.reconciliation_generation,
			current_group.revision AS current_revision, target.captured_group_revision
			FROM matching_run_target target
			JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
			JOIN incoming_group current_group ON current_group.id=target.group_id
			WHERE target.run_id=? ORDER BY generation.group_id`, operationID).Scan(ctx, &targets); err != nil {
			return fmt.Errorf("fail matching delivery: lock target generations: %w", err)
		}
		staleTargets := len(targets) == 0
		for _, target := range targets {
			if target.CurrentRunID == nil || *target.CurrentRunID != operationID || target.HighWater != target.TargetGeneration || target.CurrentRevision == nil || *target.CurrentRevision != target.CapturedRevision {
				staleTargets = true
				break
			}
		}
		switch runPlan.FenceVersion {
		case 1:
			var groupingNeedsRefresh bool
			if err := tx.NewRaw(`SELECT needs_refresh FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &groupingNeedsRefresh); err != nil {
				return fmt.Errorf("fail matching delivery: check grouping freshness: %w", err)
			}
			if groupingNeedsRefresh {
				staleTargets = true
			}
		case 2:
			if err := validateMatchingRunFence(ctx, tx, operationID, runPlan.FenceVersion); err != nil {
				if !refreshArtist || !errors.Is(err, ErrIncomingMatchConflict) {
					return err
				}
				staleTargets = true
			}
		default:
			return fmt.Errorf("fail matching delivery: unsupported fence version %d", runPlan.FenceVersion)
		}
		if staleTargets && !refreshArtist {
			return nil
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if operation.Kind != "matching_evaluation_v1" || operation.Attempt != operationAttempt || operation.State != "running" || operation.RiverJobID == nil || *operation.RiverJobID != riverJobID {
			return nil
		}
		var run matchingClaimRun
		if err := tx.NewRaw(`SELECT state, execution_epoch, active_river_job_id, active_river_attempt FROM matching_run WHERE id=? FOR UPDATE`, operationID).Scan(ctx, &run); err != nil {
			return fmt.Errorf("fail matching delivery: lock run: %w", err)
		}
		if run.State != "running" || run.ExecutionEpoch != claim.ExecutionEpoch || run.ActiveRiverJobID == nil || *run.ActiveRiverJobID != riverJobID || run.ActiveRiverAttempt == nil || *run.ActiveRiverAttempt != claim.RiverAttempt {
			return nil
		}
		var registered bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_delivery WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL)`, operationID, riverJobID, operationAttempt).Scan(ctx, &registered); err != nil {
			return fmt.Errorf("fail matching delivery: validate registration: %w", err)
		}
		if !registered {
			return nil
		}
		now := time.Now().UTC()
		operation.State, operation.Stage, operation.SafeError = "failed", "failed", &safeMessage
		operation.FinishedAt, operation.UpdatedAt = &now, now
		if _, err := tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "updated_at").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("fail matching delivery: update operation: %w", err)
		}
		if _, err := tx.NewRaw(`UPDATE matching_run SET state='failed', active_river_job_id=NULL, active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=? WHERE id=? AND execution_epoch=?`, now, operationID, claim.ExecutionEpoch).Exec(ctx); err != nil {
			return fmt.Errorf("fail matching delivery: update run: %w", err)
		}
		if !refreshArtist {
			for _, target := range targets {
				if target.ReconciliationGeneration == nil || target.RequestedGeneration != *target.ReconciliationGeneration {
					continue
				}
				outage, err := currentMatchingMusicBrainzOutage(ctx, tx, target.GroupID)
				if err != nil {
					return err
				}
				if outage != operationID {
					continue
				}
				if err := RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{target.GroupID}); err != nil {
					return fmt.Errorf("fail matching delivery: request local fallback: %w", err)
				}
				if err := recordScanPipelineMatchingFollowup(ctx, tx, operationID, target.GroupID); err != nil {
					return err
				}
				if _, err := tx.NewRaw(`UPDATE operation SET stage=? WHERE id=?`, matchingLocalFallbackPendingStage, operationID).Exec(ctx); err != nil {
					return fmt.Errorf("fail matching delivery: record local fallback obligation: %w", err)
				}
			}
		}
		if refreshArtist && !staleTargets {
			for _, target := range targets {
				if target.ReconciliationGeneration != nil && target.RequestedGeneration != *target.ReconciliationGeneration {
					continue
				}
				if err := requestFrozenMatchingRefresh(ctx, tx, operationID, target.GroupID); err != nil {
					return fmt.Errorf("fail matching delivery: request fresh artist matching: %w", err)
				}
			}
		}
		if _, err := tx.NewRaw(`UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND consumed_at IS NULL`, now, operationID, riverJobID).Exec(ctx); err != nil {
			return fmt.Errorf("fail matching delivery: consume delivery: %w", err)
		}
		changed = true
		return nil
	})
	return changed, err
}
