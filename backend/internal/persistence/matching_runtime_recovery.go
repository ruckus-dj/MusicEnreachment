package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

const matchingInterrupted = "Matching was interrupted before completion. Retry to evaluate the current inputs."

type matchingRuntimeRecoveryCandidate struct {
	RunID      uuid.UUID `bun:"run_id"`
	Attempt    int       `bun:"operation_attempt"`
	Revision   int64     `bun:"revision"`
	Phase      string    `bun:"current_phase"`
	CurrentJob *int64    `bun:"current_river_job_id"`
}

// RecoverMatchingRuntime repairs registered evaluation and calculation
// deliveries left behind by a crashed or restarted worker.
func (repository *SetupManagerRepository) RecoverMatchingRuntime(ctx context.Context, client RiverInserter) error {
	return repository.recoverMatchingRuntime(ctx, client, 0)
}

// RecoverMatchingRuntimeForTerminalJob handles only work owned by the given
// terminal or deleted River delivery. A reconnect should use RecoverMatchingRuntime
// to discover notifications missed while offline.
func (repository *SetupManagerRepository) RecoverMatchingRuntimeForTerminalJob(ctx context.Context, client RiverInserter, jobID int64) error {
	if jobID < 1 {
		return fmt.Errorf("recover matching runtime: invalid River job ID")
	}
	return repository.recoverMatchingRuntime(ctx, client, jobID)
}

func (repository *SetupManagerRepository) recoverMatchingRuntime(ctx context.Context, client RiverInserter, jobID int64) error {
	if client == nil {
		client = repository.riverInserter
	}
	if client == nil {
		return fmt.Errorf("recover matching runtime: River client is required")
	}
	if err := recoverMatchingRechecks(ctx, repository.db, client, jobID); err != nil {
		return err
	}
	if jobID == 0 {
		if err := repository.QuiesceObsoleteAutomaticMatchingRuns(ctx); err != nil {
			return fmt.Errorf("recover matching runtime: quiesce obsolete automatic runs: %w", err)
		}
	}
	var candidates []matchingRuntimeRecoveryCandidate
	err := repository.db.NewRaw(`
		SELECT run.id AS run_id, operation.attempt AS operation_attempt, COALESCE(acquisition.revision,0) AS revision,
			COALESCE(acquisition.current_phase,'') AS current_phase, operation.river_job_id AS current_river_job_id
		FROM matching_run run
			JOIN operation ON operation.id=run.operation_id
			LEFT JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
			LEFT JOIN river_job job ON job.id=operation.river_job_id
			WHERE operation.kind='matching_evaluation_v1' AND run.quiesced_at IS NULL
			AND operation.state IN ('queued','running')
			AND (run.current_river_job_id=operation.river_job_id OR
			     (run.current_river_job_id IS NULL AND run.state='queued' AND run.active_river_job_id IS NULL))
			AND run.state IN ('queued','running','waiting_provider')
			AND (job.id IS NULL OR job.state IN ('completed','cancelled','discarded'))
			AND EXISTS (SELECT 1 FROM matching_delivery owned WHERE owned.run_id=run.id
			  AND owned.river_job_id=operation.river_job_id AND owned.operation_attempt=operation.attempt
			  AND owned.consumed_at IS NULL)
			AND (? = 0 OR operation.river_job_id=?)
		ORDER BY run.id`, jobID, jobID).Scan(ctx, &candidates)
	if err != nil {
		return fmt.Errorf("recover matching runtime: list candidates: %w", err)
	}
	for _, candidate := range candidates {
		if candidate.CurrentJob == nil || jobID != 0 && *candidate.CurrentJob != jobID {
			continue
		}
		switch candidate.Phase {
		case MatchingAcquisitionCurrentFallbackWait, MatchingAcquisitionCurrentFallbackCalculation:
			if err := repository.recoverCurrentFallbackDelivery(ctx, client, candidate); err != nil {
				return fmt.Errorf("recover matching runtime: recover current fallback delivery: %w", err)
			}
		case MatchingAcquisitionCurrentArtistCalculation:
			if _, err := repository.dispatchCurrentArtistCalculation(ctx, client, candidate.RunID, currentArtistDispatch{
				JobID: *candidate.CurrentJob, Recovery: true, Attempt: candidate.Attempt, Revision: candidate.Revision,
			}); err != nil {
				return fmt.Errorf("recover matching runtime: recover current artist delivery: %w", err)
			}
		default:
			if err := repository.recoverEarlyMatchingDelivery(ctx, client, candidate); err != nil {
				return fmt.Errorf("recover matching runtime: recover evaluation delivery: %w", err)
			}
		}
	}
	return nil
}

func (repository *SetupManagerRepository) recoverCurrentFallbackDelivery(
	ctx context.Context, client RiverInserter, candidate matchingRuntimeRecoveryCandidate,
) error {
	kind := currentFallbackDeliveryKind(candidate.Phase)
	if kind == "" || candidate.CurrentJob == nil {
		return nil
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		owner, err := observeCurrentArtistRoute(ctx, tx, candidate.RunID, currentArtistDispatch{
			JobID: *candidate.CurrentJob, Recovery: true, Attempt: candidate.Attempt,
			FallbackWake: candidate.Phase == MatchingAcquisitionCurrentFallbackWait,
		}, kind)
		if err != nil || owner == nil {
			return err
		}
		route, err := readCurrentFallbackCalculationRoute(ctx, tx, candidate.RunID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (route.Revision != candidate.Revision || route.Phase != candidate.Phase) {
			return nil
		}
		if err != nil {
			return err
		}
		owner.cursor = currentMatchingCursor{phase: route.Phase, revision: route.Revision}
		if route.decision != nil {
			generation, err := lockCurrentFallbackGeneration(ctx, tx, candidate.RunID, route.GroupID)
			if err != nil {
				return err
			}
			owner.decision = route.decision
			if !generation.Owned || generation.Superseded || route.obsoleteDecision(generation) {
				return owner.transition(ctx, tx, client, currentArtistTransition{state: "succeeded"}, time.Now().UTC())
			}
		}
		now := time.Now().UTC()
		if route.Phase == MatchingAcquisitionCurrentFallbackCalculation || !owner.jobMissing {
			return owner.transition(ctx, tx, client, currentArtistTransition{
				state: "failed", failure: matchingInterrupted,
			}, now)
		}
		next := parkCurrentFallbackDelivery(candidate.RunID, now)
		if fallbackWindowClosed(owner.operation) {
			// Recover the observation immediately. It reinstalls the exact
			// child cutoff if the missing delivery was a deadline wake.
			next = parkCurrentFallbackUntil(candidate.RunID, now)
		}
		return owner.transition(ctx, tx, client, next, now)
	})
	if errors.Is(err, errMatchingClaimLost) {
		return nil
	}
	return err
}

func (repository *SetupManagerRepository) recoverEarlyMatchingDelivery(
	ctx context.Context, client RiverInserter, candidate matchingRuntimeRecoveryCandidate,
) error {
	jobID := *candidate.CurrentJob
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		// Redelivery does not consume any source/provider evidence. Its exact
		// owner checks the current inputs upon claiming the replacement.
		var job struct {
			State string
			Exact bool
		}
		operationID := candidate.RunID.String()
		err := tx.NewRaw(`SELECT state,kind=? AND (
				((queue=? OR (? AND queue=?)) AND args=jsonb_build_object('operation_id',?::text)) OR
				(queue=? AND args=jsonb_build_object('operation_id',?::text,'recovery_version',?::integer))
			) AS exact FROM river_job WHERE id=? FOR UPDATE`,
			(MatchingEvaluationWakeArgs{}).Kind(),
			MatchingLocalQueue, candidate.Phase == MatchingAcquisitionReleaseHydration, MusicBrainzFetchQueue, operationID,
			MusicBrainzFetchQueue, operationID, policy.RecoveryPlanVersion,
			jobID,
		).Scan(ctx, &job)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return err
		}
		if !missing && (!job.Exact || job.State != "completed" && job.State != "cancelled" && job.State != "discarded") {
			return nil
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, candidate.RunID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if operation.Kind != (MatchingEvaluationWakeArgs{}).Kind() || operation.Attempt != candidate.Attempt ||
			operation.RiverJobID == nil || *operation.RiverJobID != jobID || (operation.State != "queued" && operation.State != "running") {
			return nil
		}
		var run matchingClaimRun
		err = tx.NewRaw(`SELECT state,current_river_job_id,active_river_job_id,quiesced_at FROM matching_run
			WHERE id=? AND operation_id=? FOR UPDATE`, candidate.RunID, operation.ID).Scan(ctx, &run)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if run.QuiescedAt != nil || (run.State != "queued" && run.State != "running" && run.State != "waiting_provider") ||
			run.ActiveRiverJobID != nil && *run.ActiveRiverJobID != jobID ||
			run.CurrentRiverJobID != nil && *run.CurrentRiverJobID != jobID ||
			run.CurrentRiverJobID == nil && (run.State != "queued" || run.ActiveRiverJobID != nil) {
			return nil
		}
		var phase string
		if err := tx.NewRaw(`SELECT COALESCE((SELECT current_phase FROM matching_acquisition WHERE run_id=?),'')`, candidate.RunID).Scan(ctx, &phase); err != nil {
			return err
		}
		if phase != candidate.Phase {
			return nil
		}
		var owned bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_delivery WHERE run_id=? AND river_job_id=?
			AND operation_attempt=? AND consumed_at IS NULL)`, candidate.RunID, jobID, operation.Attempt).Scan(ctx, &owned); err != nil || !owned {
			return err
		}
		if !missing {
			if run.CurrentRiverJobID == nil {
				if _, err := artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET current_river_job_id=? WHERE id=?`, jobID, candidate.RunID).Exec(ctx); err != nil {
					return err
				}
			}
			return failCurrentArtistDelivery(ctx, tx, operation, jobID, "Matching evaluation delivery ended before completion; retry the operation.")
		}
		if phase == MatchingAcquisitionReleaseHydration && operation.Stage == artistRecordingBrowseStage {
			// A lost job changes only the delivery ID, not the admission time.
			opts, err := scheduledMusicBrainzOpts(ctx, tx, operation.ID, MusicBrainzFetchOpts(operation.ProviderEndpoint, nil))
			if err != nil {
				return err
			}
			if err := replaceCurrentArtistDelivery(ctx, tx, client, operation, jobID,
				MatchingEvaluationWakeArgs{OperationID: operation.ID}, opts,
				"queued", artistRecordingBrowseStage, time.Now().UTC()); err != nil {
				return err
			}
			return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "retain recording browse admission",
				`UPDATE matching_delivery replacement SET registered_at=prior.registered_at
				FROM matching_delivery prior WHERE prior.run_id=? AND prior.river_job_id=? AND prior.operation_attempt=?
				AND replacement.run_id=prior.run_id AND replacement.operation_attempt=prior.operation_attempt
				AND replacement.river_job_id=? AND replacement.consumed_at IS NULL`,
				operation.ID, jobID, operation.Attempt, *operation.RiverJobID)
		}
		return replaceCurrentArtistDelivery(ctx, tx, client, operation, jobID,
			MatchingEvaluationWakeArgs{OperationID: operation.ID}, nil, "queued", "evaluation_queued", time.Now().UTC())
	})
}

const matchingApplyDeferredByToolInstall = "deferred:tool_installation"

const matchingApplyWaitingLocal = "waiting_local"

// Matches operation_matching_apply_waiting_local_idx. A parked operation owns
// no River delivery. A terminal notification for its former job is harmless.
const parkedApplySQL = `SELECT op.id, op.provider_execution_epoch
	FROM operation op JOIN matching_apply_request r ON r.apply_operation_id=op.id
	WHERE op.kind='matching_apply_v1' AND op.state='running' AND op.stage='` + matchingApplyWaitingLocal + `'
	AND op.river_job_id IS NULL AND op.provider_delivery_claimed_at IS NULL
	AND NOT EXISTS (SELECT FROM matching_apply_receipt WHERE apply_operation_id=op.id)`

// Local commits normally resume their own group. On startup and incoming
// change notifications also release waits whose owner, generation or priority
// changed. This is a delivery hint only. Apply must validate all rights again.
const releasedApplySQL = parkedApplySQL + `
	AND NOT EXISTS (
		SELECT FROM incoming_matching_generation g
		JOIN incoming_group i ON i.id=g.group_id AND NOT i.manual
		JOIN matching_run_target t ON t.group_id=g.group_id AND t.run_id=g.current_run_id
			AND t.reconciliation_generation=g.requested_generation
		JOIN incoming_match_evaluation e ON e.group_id=g.group_id AND e.target_run_id=t.run_id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.group_id
		WHERE g.group_id=r.group_id AND t.run_id=r.parent_run_id AND e.evaluation_revision=r.evaluation_revision
		AND COALESCE(a.mode,'automatic')='automatic' AND COALESCE(a.revision,0)=e.matching_authority_revision
		AND g.pending_local_editions<>'{}'::jsonb
		AND g.catalog_apply_receipt->>'generation' IS DISTINCT FROM g.requested_generation::text
		AND EXISTS (SELECT FROM (` + catalogPoliciesSQL + `) l, (` + catalogPoliciesSQL + `) m
			WHERE l.code='local' AND m.code='musicbrainz' AND l.enabled AND m.enabled AND l.priority<m.priority)
	)`

type parkedApply struct {
	ID    uuid.UUID
	Epoch int64 `bun:"provider_execution_epoch"`
}

func recoverReleasedLocalApplies(ctx context.Context, db bun.IDB, client RiverInserter) error {
	var ready []parkedApply
	if err := db.NewRaw(releasedApplySQL).Scan(ctx, &ready); err != nil {
		return err
	}
	for _, delivery := range ready {
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			return delivery.resume(ctx, tx, client, true)
		}); err != nil {
			return err
		}
	}
	return nil
}

// Caller holds the generation lock. The transaction also owns the change
// that resolved or superseded the outstanding Local check.
func resumeLocalAppliesTx(ctx context.Context, tx bun.Tx, client RiverInserter, groupID uuid.UUID) error {
	var ready []parkedApply
	if err := tx.NewRaw(parkedApplySQL+" AND r.group_id=? ORDER BY op.id", groupID).Scan(ctx, &ready); err != nil {
		return err
	}
	for _, delivery := range ready {
		if err := delivery.resume(ctx, tx, client, false); err != nil {
			return err
		}
	}
	return nil
}

func (delivery parkedApply) resume(ctx context.Context, tx bun.Tx, client RiverInserter, recovery bool) error {
	query := parkedApplySQL
	if recovery {
		query = releasedApplySQL
	}
	var locked parkedApply
	err := tx.NewRaw(query+" AND op.id=? AND op.provider_execution_epoch=? FOR UPDATE OF op",
		delivery.ID, delivery.Epoch).Scan(ctx, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if client == nil {
		return fmt.Errorf("resume matching apply: River client is required")
	}
	next, err := client.InsertTx(ctx, tx.Tx, MatchingApplyOperationArgs{OperationID: locked.ID}, nil)
	if err != nil {
		return fmt.Errorf("resume matching apply: %w", err)
	}
	if next == nil || next.Job == nil || next.Job.ID < 1 || next.Job.State != "available" {
		return fmt.Errorf("resume matching apply: invalid River delivery")
	}
	_, err = tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='queued', stage='queued',
		river_job_id=?, updated_at=now() WHERE id=?`), next.Job.ID, locked.ID).Exec(ctx)
	return err
}

// RecoverUndeliveredMatchingApplies replaces missing deliveries and rearms
// terminal deliveries deferred by tool installation. Other deliveries that
// exhausted their attempts settle failed and may be explicitly retried.
func (repository *SetupManagerRepository) RecoverUndeliveredMatchingApplies(ctx context.Context, client RiverInserter) error {
	if client == nil {
		client = repository.riverInserter
	}
	if err := recoverReleasedLocalApplies(ctx, repository.db, client); err != nil {
		return err
	}
	return repository.recoverUndeliveredMatchingApplies(ctx, client, 0)
}

// RecoverMatchingApplyForTerminalJob handles only the supplied current
// terminal or deleted River delivery.
func (repository *SetupManagerRepository) RecoverMatchingApplyForTerminalJob(ctx context.Context, client RiverInserter, jobID int64) error {
	if jobID < 1 {
		return fmt.Errorf("recover matching apply: invalid River job ID")
	}
	return repository.recoverUndeliveredMatchingApplies(ctx, client, jobID)
}

func (repository *SetupManagerRepository) recoverUndeliveredMatchingApplies(ctx context.Context, client RiverInserter, jobID int64) error {
	var candidates []struct {
		ID      uuid.UUID
		Attempt int
		JobID   int64 `bun:"river_job_id"`
		Stage   string
		Missing bool
	}
	if err := repository.db.NewRaw(`
		SELECT operation.id, operation.attempt, operation.river_job_id, operation.stage, job.id IS NULL AS missing
		FROM operation LEFT JOIN river_job job ON job.id=operation.river_job_id
		WHERE operation.kind=? AND operation.state IN ('queued', 'running')
		  AND (
		    (job.kind=? AND job.queue=? AND job.args=jsonb_build_object('operation_id', operation.id::text)
		     AND job.state IN ('completed', 'cancelled', 'discarded'))
		    OR (operation.river_job_id > 0 AND job.id IS NULL)
		  )
		  AND (? = 0 OR operation.river_job_id=?)
		ORDER BY operation.created_at, operation.id`,
		MatchingApplyOperationKind, MatchingApplyOperationKind, MatchingLocalQueue,
		jobID, jobID).Scan(ctx, &candidates); err != nil {
		return fmt.Errorf("list matching applies without a delivery: %w", err)
	}
	for _, candidate := range candidates {
		if !candidate.Missing && candidate.Stage != matchingApplyDeferredByToolInstall {
			if err := repository.failTerminalMatchingApply(ctx, candidate.ID, candidate.Attempt, candidate.JobID); err != nil {
				return fmt.Errorf("settle terminal matching apply %s: %w", candidate.ID, err)
			}
			continue
		}
		if _, err := repository.requeueMatchingApplyOperation(ctx, candidate.ID, client,
			MatchingApplyOperationArgs{OperationID: candidate.ID}, nil, true, candidate.Attempt, candidate.JobID); err != nil {
			return fmt.Errorf("recover undelivered matching apply %s: %w", candidate.ID, err)
		}
	}
	return nil
}

func (repository *SetupManagerRepository) failTerminalMatchingApply(ctx context.Context, id uuid.UUID, attempt int, jobID int64) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		operation, err := repository.GetOperationForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if operation.Kind != MatchingApplyOperationKind || operation.Attempt != attempt ||
			operation.RiverJobID == nil || *operation.RiverJobID != jobID ||
			operation.Stage == matchingApplyDeferredByToolInstall ||
			(operation.State != "queued" && operation.State != "running") {
			return nil
		}
		var state string
		err = tx.NewRaw(`SELECT state FROM river_job WHERE id=? AND kind=? AND queue=?
			AND args=jsonb_build_object('operation_id', ?::text) FOR UPDATE`,
			jobID, MatchingApplyOperationKind, MatchingLocalQueue, id.String()).Scan(ctx, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock River delivery: %w", err)
		}
		if state != "completed" && state != "cancelled" && state != "discarded" {
			return nil
		}
		var receipt bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_apply_receipt WHERE apply_operation_id=?)`, id).Scan(ctx, &receipt); err != nil {
			return fmt.Errorf("check apply receipt: %w", err)
		}
		if receipt {
			return nil
		}
		_, err = tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed', stage='failed',
			safe_error='Matching apply delivery ended before completion; retry the operation.',
			finished_at=now(), updated_at=now(), provider_delivery_claimed_at=NULL,
			provider_execution_epoch=provider_execution_epoch+1 WHERE id=?`), id).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail operation: %w", err)
		}
		return nil
	})
}

// QuiesceObsoleteAutomaticMatchingRuns installs an internal execution fence
// without changing operation/run status or completion timestamps. The proof is
// deliberately limited to current-state automatic intent generations 2 and 3;
// malformed, dirty, manually-owned, or merely old runs are not classified.
func (repository *SetupManagerRepository) QuiesceObsoleteAutomaticMatchingRuns(ctx context.Context) error {
	return quiesceObsoleteAutomaticMatchingRuns(ctx, repository.db, nil)
}

// QuiesceObsoleteAutomaticMatchingRunsForGroups applies the same proof-based
// fence only to the supplied groups. A normal reconciliation admission calls it
// after replacing a group's current run so that group's obsolete deliveries do
// not wait for the hourly runtime recovery sweep. Matching evaluations also run
// outside the serial matching queue, so a delivery may become live between
// admission and this pass. Runs with a live execution owner or a stale grouping
// are still skipped and remain recovery work rather than being settled as a
// generic success here.
func (repository *SourceInventoryRepository) QuiesceObsoleteAutomaticMatchingRunsForGroups(ctx context.Context, groupIDs []uuid.UUID) error {
	normalized, err := normalizeMatchingQuiescenceGroups(groupIDs)
	if err != nil {
		return err
	}
	if len(normalized) == 0 {
		return nil
	}
	return quiesceObsoleteAutomaticMatchingRuns(ctx, repository.db, normalized)
}

func normalizeMatchingQuiescenceGroups(groupIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(groupIDs) == 0 {
		return nil, nil
	}
	seen := make(map[uuid.UUID]struct{}, len(groupIDs))
	normalized := make([]uuid.UUID, 0, len(groupIDs))
	for _, groupID := range groupIDs {
		if groupID == uuid.Nil {
			return nil, fmt.Errorf("quiesce obsolete automatic matching runs: group identity is required")
		}
		if _, duplicate := seen[groupID]; duplicate {
			continue
		}
		seen[groupID] = struct{}{}
		normalized = append(normalized, groupID)
	}
	return normalized, nil
}

func quiesceObsoleteAutomaticMatchingRuns(ctx context.Context, db bun.IDB, groupIDs []uuid.UUID) error {
	candidates, err := matchingObsoleteQuiescenceCandidateRunIDs(ctx, db, groupIDs)
	if err != nil {
		return err
	}
	for _, runID := range candidates {
		if err := quiesceObsoleteAutomaticMatchingRun(ctx, db, runID); err != nil {
			return err
		}
	}
	return nil
}

// matchingObsoleteQuiescenceCandidateRunIDs applies the current-state proof
// predicates. A non-nil group list restricts the scan to those groups; an empty
// list preserves the full runtime-recovery sweep.
func matchingObsoleteQuiescenceCandidateRunIDs(ctx context.Context, db bun.IDB, groupIDs []uuid.UUID) ([]uuid.UUID, error) {
	query := `SELECT run.id
		FROM matching_run run
		JOIN operation parent ON parent.id=run.operation_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
		JOIN matching_run_target target ON target.run_id=run.id
		JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
		WHERE `
	args := make([]any, 0, 1)
	if len(groupIDs) > 0 {
		query += `target.group_id IN (?) AND `
		args = append(args, bun.List(groupIDs))
	}
	query += `acquisition.intent_version IN (2,3)
		  AND acquisition.current_phase<>'artist_current_calculation' AND run.pending_artist_decision IS NULL
		  AND parent.kind='matching_evaluation_v1' AND parent.state IN ('queued','running','failed')
		  AND run.state IN ('queued','running','waiting_provider') AND run.quiesced_at IS NULL
		  AND target.reconciliation_generation IS NOT NULL
		  AND generation.requested_generation > target.reconciliation_generation
		  AND generation.high_water > target.target_generation
		  AND generation.current_run_id IS DISTINCT FROM run.id
		ORDER BY run.id`
	var candidates []uuid.UUID
	if err := db.NewRaw(query, args...).Scan(ctx, &candidates); err != nil {
		return nil, fmt.Errorf("list potentially obsolete automatic matching runs: %w", err)
	}
	return candidates, nil
}

func quiesceObsoleteAutomaticMatchingRun(ctx context.Context, db bun.IDB, runID uuid.UUID) error {
	return db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("lock output admission gate: %w", err)
		}
		if err := lockMatchingRunSources(ctx, tx, runID); err != nil {
			return fmt.Errorf("lock source mutation gate: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock provider configuration: %w", err)
		}
		var target struct {
			GroupID uuid.UUID `bun:"group_id"`
		}
		if err := tx.NewRaw(`SELECT target.group_id FROM matching_run_target target WHERE target.run_id=?`, runID).Scan(ctx, &target); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("read obsolete matching target: %w", err)
		}
		var locked uuid.UUID
		if err := tx.NewRaw(`SELECT group_id FROM incoming_matching_generation WHERE group_id=? FOR UPDATE`, target.GroupID).Scan(ctx, &locked); err != nil {
			return fmt.Errorf("lock obsolete matching request generation: %w", err)
		}
		// Delivery consumption locks the parent operation before the matching run.
		// Keep the same order explicitly; a joined FOR UPDATE leaves row-lock order
		// to the planner and can deadlock against that consumer.
		var lockedParent uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM operation WHERE id=(SELECT operation_id FROM matching_run WHERE id=?) FOR UPDATE`, runID).Scan(ctx, &lockedParent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("lock obsolete matching parent operation: %w", err)
		}
		var lockedRun uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM matching_run WHERE id=? FOR UPDATE`, runID).Scan(ctx, &lockedRun); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("lock obsolete matching run: %w", err)
		}
		var proof struct {
			IntentVersion           int        `bun:"intent_version"`
			CurrentPhase            string     `bun:"current_phase"`
			Mode                    string     `bun:"mode"`
			Request                 int64      `bun:"reconciliation_generation"`
			TargetHighWater         int64      `bun:"target_generation"`
			Requested               int64      `bun:"requested_generation"`
			HighWater               int64      `bun:"high_water"`
			CurrentRun              *uuid.UUID `bun:"current_run_id"`
			State                   string     `bun:"state"`
			OperationState          string     `bun:"operation_state"`
			ActiveJob               *int64     `bun:"active_river_job_id"`
			ActiveAttempt           *int       `bun:"active_river_attempt"`
			ActiveEpoch             *int64     `bun:"active_execution_epoch"`
			QuiescedAt              *time.Time `bun:"quiesced_at"`
			ProviderSourceID        uuid.UUID  `bun:"provider_source_id"`
			ProviderIdentity        string     `bun:"provider_configuration_identity"`
			CurrentProviderIdentity string     `bun:"current_provider_identity"`
			SourceIdentity          string     `bun:"source_identity"`
		}
		if err := tx.NewRaw(`SELECT acquisition.intent_version, acquisition.current_phase,
			run.immutable_plan->>'mode' AS mode,
			target.reconciliation_generation, target.target_generation, generation.requested_generation, generation.high_water,
			generation.current_run_id, run.state, parent.state AS operation_state, run.quiesced_at,
			run.active_river_job_id,run.active_river_attempt,run.active_execution_epoch,
			run.provider_source_id, run.provider_configuration_identity,
				(SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity') AS current_provider_identity,
				(SELECT configuration_identity FROM provider_source WHERE id=run.provider_source_id) AS source_identity
				FROM matching_run run JOIN operation parent ON parent.id=run.operation_id
				JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
				JOIN matching_run_target target ON target.run_id=run.id AND target.group_id=?
				JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
				WHERE run.id=? AND run.pending_artist_decision IS NULL`, target.GroupID, runID).Scan(ctx, &proof); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("read obsolete matching proof: %w", err)
		}
		if proof.QuiescedAt != nil || proof.CurrentPhase == MatchingAcquisitionCurrentArtistCalculation ||
			(proof.IntentVersion != 2 && proof.IntentVersion != 3) || proof.Mode != "automatic" ||
			proof.Request <= 0 || proof.Requested <= proof.Request || proof.HighWater <= proof.TargetHighWater || proof.CurrentRun != nil && *proof.CurrentRun == runID ||
			proof.ProviderIdentity == "" || proof.ProviderIdentity != proof.CurrentProviderIdentity || proof.ProviderIdentity != proof.SourceIdentity ||
			(proof.State != "queued" && proof.State != "running" && proof.State != "waiting_provider") ||
			(proof.OperationState != "queued" && proof.OperationState != "running" && proof.OperationState != "failed") {
			return nil
		}
		if proof.ActiveJob != nil || proof.ActiveAttempt != nil || proof.ActiveEpoch != nil {
			return nil
		}
		var dirty bool
		if err := tx.NewRaw(`SELECT needs_refresh FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &dirty); err != nil {
			return fmt.Errorf("read grouping freshness for obsolete matching proof: %w", err)
		}
		if dirty {
			return nil
		}
		if err := validateMatchingRunFenceForObsolescence(ctx, tx, runID); err != nil {
			// A stale request is tolerated by the proof validator; any other failure
			// is ambiguity or infrastructure failure and must never classify obsolete.
			return nil
		}
		deliveriesValid, err := cancelObsoleteMatchingDeliveries(ctx, tx, runID)
		if err != nil {
			return err
		}
		if !deliveriesValid {
			return nil
		}
		var liveJobs bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM matching_delivery delivery JOIN river_job job ON job.id=delivery.river_job_id
			WHERE delivery.run_id=? AND job.state IN ('available','pending','running','retryable','scheduled'))`, runID).Scan(ctx, &liveJobs); err != nil {
			return fmt.Errorf("check obsolete matching deliveries: %w", err)
		}
		var liveOwner bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_run WHERE id=? AND active_river_job_id IS NOT NULL)`, runID).Scan(ctx, &liveOwner); err != nil {
			return fmt.Errorf("check obsolete matching execution owner: %w", err)
		}
		if liveJobs || liveOwner {
			return nil
		}
		result, err := artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET quiesced_at=transaction_timestamp()
			WHERE id=? AND quiesced_at IS NULL AND active_river_job_id IS NULL
			AND active_river_attempt IS NULL AND active_execution_epoch IS NULL`, runID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("mark obsolete matching run quiescent: %w", err)
		}
		if err := requireRowsAffected(result, 1, "mark obsolete matching run quiescent"); err != nil {
			return err
		}
		if proof.CurrentRun != nil {
			return recordScanPipelineMatchingReplacement(ctx, tx, runID, *proof.CurrentRun, target.GroupID, proof.Request)
		}
		return nil
	})
}

func cancelObsoleteMatchingDeliveries(ctx context.Context, tx bun.Tx, runID uuid.UUID) (bool, error) {
	var jobs []struct {
		ID            int64           `bun:"id"`
		Kind          string          `bun:"kind"`
		Args          json.RawMessage `bun:"args"`
		Attempt       int             `bun:"attempt"`
		State         string          `bun:"state"`
		Delivery      int             `bun:"operation_attempt"`
		ParentAttempt int             `bun:"parent_attempt"`
	}
	if err := tx.NewRaw(`SELECT job.id,job.kind,job.args,job.attempt,job.state,delivery.operation_attempt,parent.attempt AS parent_attempt
		FROM matching_delivery delivery JOIN river_job job ON job.id=delivery.river_job_id
		JOIN matching_run run ON run.id=delivery.run_id JOIN operation parent ON parent.id=run.operation_id
		WHERE delivery.run_id=? ORDER BY job.id FOR UPDATE OF job`, runID).Scan(ctx, &jobs); err != nil {
		return false, fmt.Errorf("lock obsolete matching deliveries: %w", err)
	}
	var registrationCount int
	if err := tx.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, runID).Scan(ctx, &registrationCount); err != nil {
		return false, fmt.Errorf("count obsolete matching delivery registrations: %w", err)
	}
	if registrationCount != len(jobs) {
		return false, nil
	}
	for _, job := range jobs {
		var args struct {
			OperationID uuid.UUID `json:"operation_id"`
		}
		var encodedArgs map[string]json.RawMessage
		if json.Unmarshal(job.Args, &encodedArgs) != nil || len(encodedArgs) != 1 || encodedArgs["operation_id"] == nil ||
			json.Unmarshal(encodedArgs["operation_id"], &args.OperationID) != nil ||
			job.Kind != (MatchingEvaluationWakeArgs{}).Kind() || args.OperationID != runID ||
			job.Delivery < 1 || job.Delivery > job.ParentAttempt || job.Attempt < 0 {
			return false, nil
		}
	}
	for _, job := range jobs {
		if job.State == "running" {
			return false, nil
		}
	}
	var liveOwner bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_run WHERE id=? AND active_river_job_id IS NOT NULL)`, runID).Scan(ctx, &liveOwner); err != nil {
		return false, fmt.Errorf("check obsolete matching execution owner: %w", err)
	}
	if liveOwner {
		return false, nil
	}
	for _, job := range jobs {
		if job.State != "available" && job.State != "pending" && job.State != "retryable" && job.State != "scheduled" {
			continue
		}
		if _, err := tx.NewRaw(`UPDATE river_job SET state='cancelled',finalized_at=transaction_timestamp(),
			metadata=jsonb_set(COALESCE(metadata,'{}'::jsonb),'{cancel_attempted_at}',to_jsonb(transaction_timestamp()),true)
			WHERE id=? AND state IN ('available','pending','retryable','scheduled')`, job.ID).Exec(ctx); err != nil {
			return false, fmt.Errorf("cancel obsolete matching delivery %d: %w", job.ID, err)
		}
	}
	if _, err := artistSearchWrite(tx, artistSearchRunChildMutation, `UPDATE matching_delivery delivery SET consumed_at=transaction_timestamp()
		FROM river_job job WHERE delivery.run_id=? AND delivery.river_job_id=job.id
		AND delivery.consumed_at IS NULL AND job.state IN ('completed','cancelled','discarded')`, runID).Exec(ctx); err != nil {
		return false, fmt.Errorf("administratively dispose terminal obsolete matching registrations: %w", err)
	}
	return true, nil
}

// IsMatchingRuntimeScannerOwnedOperation protects quiesced runs from generic
// interruption recovery and leaves current matching deliveries to matching recovery.
func (repository *SetupManagerRepository) IsMatchingRuntimeScannerOwnedOperation(ctx context.Context, operationID uuid.UUID) (bool, error) {
	var owned bool
	err := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM matching_run run
		LEFT JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
		JOIN operation parent ON parent.id=run.operation_id
		WHERE run.operation_id=? AND (run.quiesced_at IS NOT NULL OR
			acquisition.current_phase IN ('artist_current_calculation','fallback_current_wait','fallback_current_calculation')
			OR (run.state='waiting_provider' AND parent.state='queued' AND parent.stage=?
				AND acquisition.current_phase='admitted'))
	)`, operationID, matchingArtistSearchRetryWaitStage).Scan(ctx, &owned)
	if err != nil {
		return false, fmt.Errorf("check scanner-owned matching operation: %w", err)
	}
	if owned {
		return true, nil
	}
	owned, err = repository.automaticArtistReviewWaitStillCurrent(ctx, operationID)
	if err != nil {
		return false, fmt.Errorf("check automatic artist review ownership: %w", err)
	}
	return owned, nil
}

// automaticArtistReviewWaitStillCurrent recognizes a completed automatic
// artist-search review handoff. The accepted search receipt must have been
// consumed and published against the still-current target.
func (repository *SetupManagerRepository) automaticArtistReviewWaitStillCurrent(ctx context.Context, operationID uuid.UUID) (bool, error) {
	var runID uuid.UUID
	err := repository.db.NewRaw(`SELECT run.id FROM matching_run run
		JOIN operation ON operation.id=run.operation_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
		JOIN matching_acquisition_phase phase ON phase.run_id=run.id AND phase.revision=acquisition.revision
		WHERE operation.id=? AND operation.kind='matching_evaluation_v1'
		AND operation.state='succeeded' AND operation.stage='manual_review'
		AND run.state='waiting_policy' AND run.quiesced_at IS NULL
		AND run.current_river_job_id=operation.river_job_id
		AND acquisition.intent_version=2 AND acquisition.current_phase='waiting_policy'
		AND phase.phase='waiting_policy'
		AND phase.output->>'state'='waiting_policy'
		AND phase.output->>'reason' IN ('artist_search_no_results','artist_not_fit')
		AND jsonb_array_length(phase.response_provenance)=1
		AND NOT EXISTS (SELECT 1 FROM matching_provider_dependency dependency
			WHERE dependency.parent_run_id=run.id AND dependency.terminal_outcome IS NULL)
		AND EXISTS (SELECT 1 FROM matching_delivery delivery
			WHERE delivery.run_id=run.id AND delivery.river_job_id=run.current_river_job_id
			AND delivery.operation_attempt=operation.attempt AND delivery.consumed_at IS NOT NULL)`, operationID).Scan(ctx, &runID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read automatic artist review wait: %w", err)
	}

	var phase struct {
		ResponseProvenance []byte `bun:"response_provenance"`
	}
	if err := repository.db.NewRaw(`SELECT response_provenance FROM matching_acquisition_phase
		WHERE run_id=? AND revision=(SELECT revision FROM matching_acquisition WHERE run_id=?)`, runID, runID).Scan(ctx, &phase); err != nil {
		return false, fmt.Errorf("read automatic artist review provenance: %w", err)
	}
	var provenance []matchingAcquisitionResponseProvenance
	if err := json.Unmarshal(phase.ResponseProvenance, &provenance); err != nil {
		return false, fmt.Errorf("decode automatic artist review provenance: %w", err)
	}
	if len(provenance) != 1 || provenance[0].RequestID == uuid.Nil || provenance[0].CacheKey == "" {
		return false, nil
	}

	current := false
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("check automatic artist review wait: lock output gate: %w", err)
		}
		if err := lockMatchingRunSources(ctx, tx, runID); err != nil {
			return fmt.Errorf("check automatic artist review wait: lock source mutations: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("check automatic artist review wait: lock provider configuration: %w", err)
		}
		var source struct {
			ID           uuid.UUID `bun:"provider_source_id"`
			Identity     string    `bun:"provider_configuration_identity"`
			SourceID     uuid.UUID `bun:"id"`
			SourceConfig string    `bun:"configuration_identity"`
		}
		if err := tx.NewRaw(`SELECT run.provider_source_id,run.provider_configuration_identity,
			source.id,source.configuration_identity FROM matching_run run
			JOIN provider_source source ON source.id=run.provider_source_id WHERE run.id=? FOR SHARE OF source`, runID).
			Scan(ctx, &source.ID, &source.Identity, &source.SourceID, &source.SourceConfig); err != nil {
			return fmt.Errorf("read automatic artist review provider fence: %w", err)
		}
		var configIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &configIdentity); err != nil {
			return fmt.Errorf("read current MusicBrainz configuration: %w", err)
		}
		if source.ID != source.SourceID || source.Identity == "" || source.SourceConfig != source.Identity || configIdentity != source.Identity {
			return nil
		}
		if err := validateAutomaticArtistReviewPublicationEvidence(ctx, tx, runID, provenance[0], source.Identity); err != nil {
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrIncomingMatchConflict) {
				return nil
			}
			return fmt.Errorf("validate accepted artist-search publication evidence: %w", err)
		}
		if err := validateMatchingRunFence(ctx, tx, runID, 2); err != nil {
			if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
				return nil
			}
			return fmt.Errorf("validate current automatic artist review target: %w", err)
		}
		current = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return current, nil
}

// validateAutomaticArtistReviewPublicationEvidence uses the payload copied into
// the published evaluation evidence at acceptance time. The provider cache is
// mutable and may already contain a later response for the same key.
func validateAutomaticArtistReviewPublicationEvidence(ctx context.Context, tx bun.Tx, runID uuid.UUID, provenance matchingAcquisitionResponseProvenance, configurationIdentity string) error {
	var published struct {
		GroupID            uuid.UUID       `bun:"group_id"`
		EvaluationRevision string          `bun:"evaluation_revision"`
		Evidence           json.RawMessage `bun:"evaluation_evidence"`
		ProviderSourceID   uuid.UUID       `bun:"provider_source_id"`
		Configuration      string          `bun:"provider_configuration_identity"`
		AuthorityMode      string          `bun:"matching_authority_mode"`
		AuthorityRevision  int64           `bun:"matching_authority_revision"`
		FenceVersion       int             `bun:"fence_version"`
		TargetRunID        uuid.UUID       `bun:"target_run_id"`
		TargetDigest       []byte          `bun:"target_capture_digest"`
		CapturedTarget     json.RawMessage `bun:"target_capture"`
		ProviderRequest    json.RawMessage `bun:"provider_request"`
	}
	err := tx.NewRaw(`SELECT evaluation.group_id,evaluation.evaluation_revision,evaluation.evaluation_evidence,
		evaluation.provider_source_id,evaluation.provider_configuration_identity,evaluation.matching_authority_mode,
		evaluation.matching_authority_revision,evaluation.fence_version,evaluation.target_run_id,evaluation.target_capture_digest,target.target_capture,provider_request.input_snapshot AS provider_request
		FROM incoming_match_evaluation evaluation
		JOIN matching_run_target target ON target.run_id=? AND target.group_id=evaluation.group_id
		JOIN incoming_matching_generation generation ON generation.group_id=evaluation.group_id
		JOIN matching_run run ON run.id=target.run_id AND run.provider_source_id=evaluation.provider_source_id
		JOIN matching_provider_dependency dependency ON dependency.parent_run_id=run.id AND dependency.request_id=? AND dependency.cache_key=? AND dependency.terminal_outcome='succeeded'
		JOIN operation provider_request ON provider_request.id=dependency.request_id AND provider_request.kind='provider_artist_search'
		WHERE evaluation.group_id=target.group_id AND generation.current_run_id=target.run_id
		AND evaluation.target_capture_digest=target.target_capture_digest
		AND generation.high_water>0 AND generation.high_water=target.target_generation`, runID, provenance.RequestID, provenance.CacheKey).Scan(ctx, &published)
	if err != nil {
		return fmt.Errorf("read current artist-search review publication: %w", err)
	}
	// Revision zero is the implicit original automatic authority; the target
	// capture and live run fence below still require that exact authority revision.
	if published.GroupID == uuid.Nil || published.EvaluationRevision == "" || published.ProviderSourceID == uuid.Nil ||
		published.Configuration != configurationIdentity || published.AuthorityMode != "automatic" || published.AuthorityRevision < 0 ||
		published.FenceVersion != 2 || published.TargetRunID != runID || len(published.TargetDigest) != sha256.Size {
		return ErrIncomingMatchConflict
	}
	var target struct {
		GroupID           uuid.UUID `json:"group_id"`
		AuthorityRevision int64     `json:"authority_revision"`
	}
	if err := json.Unmarshal(published.CapturedTarget, &target); err != nil || target.GroupID != published.GroupID || target.AuthorityRevision != published.AuthorityRevision {
		return ErrIncomingMatchConflict
	}
	var evidence struct {
		Accepted struct {
			RequestID     uuid.UUID       `json:"request_id"`
			CacheKey      string          `json:"cache_key"`
			PayloadSHA    string          `json:"payload_sha256"`
			PayloadBase64 string          `json:"payload_base64"`
			Request       json.RawMessage `json:"request"`
		} `json:"accepted_artist_search"`
	}
	if err := json.Unmarshal(published.Evidence, &evidence); err != nil {
		return fmt.Errorf("decode published artist-search evidence: %w", err)
	}
	accepted := evidence.Accepted
	if accepted.RequestID != provenance.RequestID || accepted.CacheKey != provenance.CacheKey || accepted.PayloadSHA != provenance.PayloadSHA || accepted.PayloadBase64 == "" {
		return ErrIncomingMatchConflict
	}
	acceptedRequest, err := canonicalMatchingJSON(accepted.Request)
	if err != nil {
		return fmt.Errorf("canonicalize published artist-search request: %w", err)
	}
	providerRequest, err := canonicalMatchingJSON(published.ProviderRequest)
	if err != nil || !bytes.Equal(acceptedRequest, providerRequest) {
		return ErrIncomingMatchConflict
	}
	payload, err := base64.StdEncoding.DecodeString(accepted.PayloadBase64)
	if err != nil {
		return fmt.Errorf("decode published artist-search payload: %w", err)
	}
	digest := sha256.Sum256(payload)
	if fmt.Sprintf("%x", digest[:]) != provenance.PayloadSHA {
		return ErrIncomingMatchConflict
	}
	return nil
}
