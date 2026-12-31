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

type MatchingDeliveryClaim struct {
	ExecutionEpoch int64
	RiverAttempt   int
	// Only an ID-only MusicBrainz wake for recording hydration grants HTTP.
	RecordingDeadline time.Time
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
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("claim matching delivery: lock source mutation compatibility: %w", err)
		}
		scopeErr := lockMatchingDeliverySourceEvidence(ctx, tx, operationID, runPlan.FenceVersion == 2)
		if scopeErr != nil && !errors.Is(scopeErr, ErrMatchingTargetNeedsRefresh) {
			return fmt.Errorf("claim matching delivery: %w", scopeErr)
		}
		if err := lockMatchingDeliveryTargetRows(ctx, tx, operationID); err != nil {
			return fmt.Errorf("claim matching delivery: lock target groups and generations: %w", err)
		}
		// Match admission's source/group-before-provider order.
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
			State       string
			Attempt     int
			AttemptedAt *time.Time
			Browse      bool
		}
		if err := tx.NewRaw(`SELECT state, attempt, attempted_at,
			queue=? AND kind='matching_evaluation_v1' AND args=jsonb_build_object('operation_id',?::text) AS browse
			FROM river_job WHERE id=? FOR UPDATE`, MusicBrainzFetchQueue, operationID, riverJobID).Scan(ctx, &river); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim matching delivery: lock River job: %w", err)
		}
		if river.State != "running" || riverAttempt < 1 || river.Attempt != riverAttempt {
			return nil
		}
		var registeredAt time.Time
		if err := tx.NewRaw(`SELECT registered_at FROM matching_delivery
			WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL`,
			operationID, riverJobID, attempt).Scan(ctx, &registeredAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim matching delivery: validate registration: %w", err)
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
		if acquisitionPhase == MatchingAcquisitionCurrentArtistCalculation || acquisitionPhase == MatchingAcquisitionCurrentFallbackCalculation ||
			acquisitionPhase == MatchingAcquisitionCurrentFallbackWait {
			return nil
		}
		// A late release wake cannot replace the registered browse and reset
		// the recording deadline, even when its River row has gone missing.
		if river.Browse != (operation.Stage == artistRecordingBrowseStage) {
			return nil
		}
		if river.Browse {
			if acquisitionPhase != MatchingAcquisitionReleaseHydration || run.CurrentRiverJobID == nil || *run.CurrentRiverJobID != riverJobID {
				return nil
			}
			if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok &&
				(!stamp.Valid() || stamp.JobID != riverJobID || stamp.Attempt != riverAttempt ||
					river.AttemptedAt == nil || !stamp.AttemptedAt.Equal(*river.AttemptedAt)) {
				return nil
			}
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
			if scopeErr != nil {
				outcome = MatchingDeliveryGroupingDirty
				return nil
			}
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
		if _, err := artistSearchDeliveryWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state='running', execution_epoch=?, current_river_job_id=?,
			active_river_job_id=?, active_river_attempt=?, active_execution_epoch=?, updated_at=? WHERE id=?`, claim.ExecutionEpoch, riverJobID, riverJobID, river.Attempt, claim.ExecutionEpoch, now, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("claim matching delivery: update run claim: %w", err)
		}
		operation.State, operation.RiverJobID, operation.UpdatedAt = "running", &riverJobID, now
		if operation.StartedAt == nil {
			operation.StartedAt = &now
		}
		if river.Browse {
			// River retries retain the original browse registration, including queue time.
			claim.RecordingDeadline = claim.artistRecordingDeadline(registeredAt)
		}
		if _, err := execMatchingDispatchOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).
			Column("state", "river_job_id", "started_at", "updated_at").WherePK()); err != nil {
			return fmt.Errorf("claim matching delivery: update operation: %w", err)
		}
		outcome = MatchingDeliveryClaimed
		return nil
	})
	return claim, outcome, err
}

// followUpObsoleteMatchingDelivery runs with source evidence and the current
// group's generation fenced. Only uncovered eligible work needs a new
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
		WHERE target.run_id=? AND NOT groups.manual`, runID).Scan(ctx, &target); err != nil {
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
	return refreshCatalogChoiceTx(ctx, tx, runID, target.GroupID)
}

type matchingClaimRun struct {
	FallbackPending        bool       `bun:"fallback_pending"`
	ProviderWakeGeneration int64      `bun:"provider_wake_generation"`
	State                  string     `bun:"state"`
	ExecutionEpoch         int64      `bun:"execution_epoch"`
	ActiveRiverJobID       *int64     `bun:"active_river_job_id"`
	ActiveRiverAttempt     *int       `bun:"active_river_attempt"`
	ActiveEpoch            *int64     `bun:"active_execution_epoch"`
	CurrentRiverJobID      *int64     `bun:"current_river_job_id"`
	QuiescedAt             *time.Time `bun:"quiesced_at"`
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
	result, err := artistSearchDeliveryWrite(repository.db, artistSearchRunMutation, `UPDATE matching_run AS run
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
		if err := countPendingNonRecordingWaveDependencies(ctx, tx, operationID, &pending); err != nil {
			return fmt.Errorf("consume pending matching delivery: check dependencies: %w", err)
		}
		wait, err := readMatchingRecordingHydrationWait(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if wait.Expired || wait.Failed || (pending == 0 && !wait.Pending) {
			return nil
		}
		now := time.Now().UTC()
		result, err := artistSearchDeliveryWrite(tx, artistSearchRunChildMutation, `UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND consumed_at IS NULL`, now, operationID, riverJobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("consume pending matching delivery: consume registration: %w", err)
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("consume pending matching delivery: delivery is no longer registered")
		}
		if _, err := artistSearchDeliveryWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state='waiting_provider', active_river_job_id=NULL, active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=? WHERE id=? AND execution_epoch=?`, now, operationID, claim.ExecutionEpoch).Exec(ctx); err != nil {
			return fmt.Errorf("consume pending matching delivery: park run: %w", err)
		}
		operation.Stage, operation.UpdatedAt = "waiting_provider", now
		if _, err := execMatchingDispatchOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).
			Column("stage", "updated_at").WherePK()); err != nil {
			return fmt.Errorf("consume pending matching delivery: park operation: %w", err)
		}
		consumed = true
		return nil
	})
	return consumed, err
}

// StaleArtistMatchingFailure is an artist evaluation rejection that may need
// fresh automatic reconciliation. Only typed canonical staleness retires the
// old delivery successfully; other already-recognized rejections remain failed.
type StaleArtistMatchingFailure struct {
	SafeMessage string
	Cause       error
}

// FailMatchingDelivery marks an admitted delivery failed only while this
// River attempt still owns the matching execution fence.
func (repository *SetupManagerRepository) FailMatchingDelivery(ctx context.Context, operationID uuid.UUID, operationAttempt int, riverJobID int64, claim MatchingDeliveryClaim, safeMessage string, facts deliverydiagnostic.Facts) (bool, error) {
	if safeMessage == "" {
		return false, fmt.Errorf("fail matching delivery: safe message is required")
	}
	return repository.finishMatchingDelivery(ctx, operationID, operationAttempt, riverJobID, claim, safeMessage, facts, nil, false, uuid.Nil)
}

// FailMatchingDeliveryForProviderDependency records the exact failed request
// observed by the acquisition, alongside the terminal delivery it caused.
func (repository *SetupManagerRepository) FailMatchingDeliveryForProviderDependency(ctx context.Context, operationID uuid.UUID, operationAttempt int, riverJobID int64, claim MatchingDeliveryClaim, requestID uuid.UUID, recordingFailure bool) (bool, error) {
	if requestID == uuid.Nil {
		return false, fmt.Errorf("fail matching delivery for provider dependency: request ID is required")
	}
	const safeMessage = "A required provider response failed, so matching cannot continue."
	// The receipt establishes which provider request failed, not why it failed.
	facts := deliverydiagnostic.Facts{Role: deliverydiagnostic.RoleProviderResponse}
	return repository.finishMatchingDelivery(ctx, operationID, operationAttempt, riverJobID, claim, safeMessage, facts, nil, recordingFailure, requestID)
}

// RefreshStaleArtistMatchingDelivery follows or requests fresh automatic
// matching under the delivery fence. Typed canonical staleness settles the
// delivery as obsolete without creating outage evidence.
func (repository *SetupManagerRepository) RefreshStaleArtistMatchingDelivery(ctx context.Context, operationID uuid.UUID, operationAttempt int, riverJobID int64, claim MatchingDeliveryClaim, failure StaleArtistMatchingFailure) (bool, error) {
	if failure.SafeMessage == "" {
		return false, fmt.Errorf("refresh stale artist matching delivery: safe message is required")
	}
	return repository.finishMatchingDelivery(ctx, operationID, operationAttempt, riverJobID, claim, failure.SafeMessage, deliverydiagnostic.FactsOf(failure.Cause), &failure, false, uuid.Nil)
}

func (repository *SetupManagerRepository) finishMatchingDelivery(ctx context.Context, operationID uuid.UUID, operationAttempt int, riverJobID int64, claim MatchingDeliveryClaim, safeMessage string, facts deliverydiagnostic.Facts, refresh *StaleArtistMatchingFailure, recordingFailure bool, failedRequestID uuid.UUID) (bool, error) {
	refreshArtist := refresh != nil
	canonicalStale := refreshArtist && errors.Is(refresh.Cause, ErrMatchingCanonicalDependenciesStale)
	recordingRetry := refreshArtist && errors.Is(refresh.Cause, errMatchingRecordingRetry)
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var runPlan struct {
			SourceID     uuid.UUID `bun:"provider_source_id"`
			Identity     string    `bun:"provider_configuration_identity"`
			FenceVersion int       `bun:"fence_version"`
			Mode         string    `bun:"mode"`
		}
		if err := tx.NewRaw(`SELECT provider_source_id, provider_configuration_identity, fence_version,
			COALESCE(immutable_plan->>'mode','') AS mode FROM matching_run WHERE id=?`, operationID).Scan(ctx, &runPlan); err != nil {
			return fmt.Errorf("fail matching delivery: read run identity: %w", err)
		}
		if canonicalStale || recordingRetry || recordingFailure {
			if runPlan.FenceVersion != 2 || runPlan.Mode != "automatic" {
				return nil
			}
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return fmt.Errorf("settle stale matching delivery: lock output admission gate: %w", err)
			}
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("fail matching delivery: lock source mutation compatibility: %w", err)
		}
		if err := lockMatchingDeliverySourceEvidence(ctx, tx, operationID, runPlan.FenceVersion == 2); err != nil {
			return fmt.Errorf("fail matching delivery: %w", err)
		}
		if err := lockMatchingDeliveryTargetRows(ctx, tx, operationID); err != nil {
			return fmt.Errorf("fail matching delivery: lock target groups and generations: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("fail matching delivery: lock provider configuration: %w", err)
		}
		var sourceIdentity string
		if err := tx.NewRaw(`SELECT configuration_identity FROM provider_source WHERE id=? FOR SHARE`, runPlan.SourceID).Scan(ctx, &sourceIdentity); err != nil {
			return fmt.Errorf("fail matching delivery: lock provider source: %w", err)
		}
		if !canonicalStale && sourceIdentity != runPlan.Identity {
			return nil
		}
		var configurationIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &configurationIdentity); err != nil {
			return fmt.Errorf("fail matching delivery: read provider configuration: %w", err)
		}
		if !canonicalStale && configurationIdentity != runPlan.Identity {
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
			// A stale delivery can retire even if its target or configuration
			// changed concurrently. The follow-up uses the locked current target.
			if !canonicalStale {
				if err := validateMatchingRunFence(ctx, tx, operationID, runPlan.FenceVersion); err != nil {
					if !refreshArtist || !errors.Is(err, ErrIncomingMatchConflict) {
						return err
					}
					staleTargets = true
				}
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
		if err := tx.NewRaw(`SELECT state, execution_epoch, active_river_job_id, active_river_attempt,
			active_execution_epoch, current_river_job_id, quiesced_at,
			COALESCE(pending_artist_decision->>'fallback'='true',false) AS fallback_pending
			FROM matching_run WHERE id=? FOR UPDATE`, operationID).Scan(ctx, &run); err != nil {
			return fmt.Errorf("fail matching delivery: lock run: %w", err)
		}
		if !currentArtistClaimMatches(run, riverJobID, claim) || run.QuiescedAt != nil ||
			run.CurrentRiverJobID == nil || *run.CurrentRiverJobID != riverJobID {
			return nil
		}
		var registrationID int64
		err = tx.NewRaw(`SELECT id FROM matching_delivery WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL FOR UPDATE`,
			operationID, riverJobID, operationAttempt).Scan(ctx, &registrationID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("fail matching delivery: lock registration: %w", err)
		}
		if recordingRetry && operation.Stage != MatchingRecordingRetryStage {
			return nil
		}
		if run.FallbackPending {
			if err := retireFallbackDecision(ctx, tx, operationID); err != nil {
				return err
			}
		}
		if canonicalStale || recordingRetry {
			if recordingRetry && !staleTargets {
				// Explicit Retry must supersede the failed manifest even when a
				// reconciliation happened to be pending beforehand.
				for _, target := range targets {
					if err := requestMatchingRunRefresh(ctx, tx, operationID, target.GroupID); err != nil {
						return err
					}
				}
			} else if err := followUpObsoleteMatchingDelivery(ctx, tx, operationID); err != nil {
				return err
			}
			if err := settleMatchingEvaluationDelivery(ctx, tx, operation, riverJobID, claim.ExecutionEpoch, "stale"); err != nil {
				return err
			}
			changed = true
			return nil
		}
		now := time.Now().UTC()
		stage := "failed"
		if recordingFailure {
			stage = MatchingRecordingFailureStage
			reason, err := requiredRecordingFailureReason(ctx, tx, operationID, failedRequestID)
			if err != nil {
				return err
			}
			safeMessage = reason
		}
		if err := writeMatchingFailureDiagnosticTx(ctx, tx, operation, riverJobID, facts); err != nil {
			return err
		}
		operation.State, operation.Stage, operation.SafeError = "failed", stage, &safeMessage
		operation.FinishedAt, operation.UpdatedAt = &now, now
		if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "updated_at").WherePK()); err != nil {
			return fmt.Errorf("fail matching delivery: update operation: %w", err)
		}
		if failedRequestID != uuid.Nil {
			if _, err := artistSearchWrite(tx, artistSearchDependencyMutation, `UPDATE matching_provider_dependency AS dependency
				SET parent_failure_at=COALESCE(dependency.parent_failure_at,parent.finished_at)
				FROM operation parent
				WHERE parent.id=dependency.parent_run_id AND parent.id=? AND dependency.request_id=?
				  AND dependency.terminal_outcome='failed' AND dependency.settled_at<=parent.finished_at`,
				operationID, failedRequestID).Exec(ctx); err != nil {
				return fmt.Errorf("fail matching delivery: attribute provider dependency: %w", err)
			}
		}
		if _, err := artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state='failed', active_river_job_id=NULL, active_river_attempt=NULL, active_execution_epoch=NULL, updated_at=? WHERE id=? AND execution_epoch=?`, now, operationID, claim.ExecutionEpoch).Exec(ctx); err != nil {
			return fmt.Errorf("fail matching delivery: update run: %w", err)
		}
		if !refreshArtist && !recordingFailure {
			for _, target := range targets {
				if target.ReconciliationGeneration == nil || target.RequestedGeneration != *target.ReconciliationGeneration {
					continue
				}
				if err := requestMatchingOutageFallback(ctx, tx, operationID, target.GroupID); err != nil {
					return err
				}
			}
		}
		if refreshArtist && !staleTargets {
			for _, target := range targets {
				if target.ReconciliationGeneration != nil && target.RequestedGeneration != *target.ReconciliationGeneration {
					continue
				}
				if err := refreshCatalogChoiceTx(ctx, tx, operationID, target.GroupID); err != nil {
					return fmt.Errorf("fail matching delivery: request fresh artist matching: %w", err)
				}
			}
		}
		if _, err := artistSearchWrite(tx, artistSearchRunChildMutation, `UPDATE matching_delivery SET consumed_at=? WHERE id=?`, now, registrationID).Exec(ctx); err != nil {
			return fmt.Errorf("fail matching delivery: consume delivery: %w", err)
		}
		changed = true
		return nil
	})
	return changed && err == nil, err
}

func requestMatchingRunRefresh(ctx context.Context, tx bun.Tx, parentRunID, groupID uuid.UUID) error {
	var automatic bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM incoming_group g
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE g.id=? AND COALESCE(a.mode,'automatic')='automatic')`, groupID).Scan(ctx, &automatic); err != nil {
		return err
	}
	if !automatic {
		return nil
	}
	if err := RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{groupID}); err != nil {
		return err
	}
	return recordScanPipelineMatchingFollowup(ctx, tx, parentRunID, groupID)
}

func settleMatchingEvaluationDelivery(ctx context.Context, tx bun.Tx, operation *Operation, riverJobID, executionEpoch int64, stage string) error {
	now := time.Now().UTC()
	operation.State, operation.Stage = "succeeded", stage
	operation.SafeError, operation.ProviderDeliveryClaimedAt = nil, nil
	operation.FinishedAt, operation.UpdatedAt = &now, now
	if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "provider_delivery_claimed_at", "updated_at").WherePK()); err != nil {
		return fmt.Errorf("settle matching evaluation delivery: complete operation: %w", err)
	}
	result, err := artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state='succeeded',active_river_job_id=NULL,active_river_attempt=NULL,active_execution_epoch=NULL,updated_at=? WHERE id=? AND execution_epoch=?`,
		now, operation.ID, executionEpoch).Exec(ctx)
	if err != nil {
		return fmt.Errorf("settle matching evaluation delivery: complete run: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		return fmt.Errorf("settle matching evaluation delivery: run completion was not applied")
	}
	result, err = artistSearchWrite(tx, artistSearchRunChildMutation, `UPDATE matching_delivery SET consumed_at=? WHERE run_id=? AND river_job_id=? AND operation_attempt=? AND consumed_at IS NULL`,
		now, operation.ID, riverJobID, operation.Attempt).Exec(ctx)
	if err != nil {
		return fmt.Errorf("settle matching evaluation delivery: consume delivery: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		return fmt.Errorf("settle matching evaluation delivery: delivery consumption was not applied")
	}
	return nil
}
