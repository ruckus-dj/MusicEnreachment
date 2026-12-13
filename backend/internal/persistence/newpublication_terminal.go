package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

const failedPublicationDeliveryError = "Publication delivery was cancelled or discarded before completion. Retry the publication to continue."
const pendingNativeInstallRecoveryError = "The file installation was interrupted. Retry to inspect and recover the reserved file without overwriting an unrelated file."

// TerminalPublicationCandidate is a bounded maintenance candidate for a
// publication whose currently registered River job is terminal or missing.
// The caller must pass the captured identity back to FailTerminalPublication;
// that method rechecks it under lock before changing state.
type TerminalPublicationCandidate struct {
	OperationID        uuid.UUID
	ApplicationAttempt int
	RiverJobID         int64
	RiverState         string
}

// ListTerminalPublicationCandidates returns current active publication
// deliveries whose registered River job is cancelled, discarded, or missing.
func (repository *SetupManagerRepository) ListTerminalPublicationCandidates(ctx context.Context, limit int) ([]TerminalPublicationCandidate, error) {
	if limit < 1 || limit > 500 {
		return nil, errors.New("terminal publication candidate limit must be between 1 and 500")
	}
	var candidates []TerminalPublicationCandidate
	err := repository.db.NewRaw(`
		SELECT o.id AS operation_id, o.attempt AS application_attempt,
		       o.river_job_id, COALESCE(j.state::text, 'missing') AS river_state
		FROM operation o
		LEFT JOIN river_job j ON j.id=o.river_job_id
		WHERE o.kind='publish_track_v1' AND o.state IN ('queued','running')
		  AND o.river_job_id IS NOT NULL
		  AND (j.id IS NULL OR j.state IN ('cancelled','discarded'))
		ORDER BY o.updated_at, o.id
		LIMIT ?`, limit).Scan(ctx, &candidates)
	if err != nil {
		return nil, fmt.Errorf("list terminal publication candidates: %w", err)
	}
	return candidates, nil
}

// RecoverTerminalPublicationJob handles one notified delivery, not a general
// maintenance sweep. The locked guard in FailTerminalPublication rechecks
// both the registered delivery and its current River state.
func (repository *SetupManagerRepository) RecoverTerminalPublicationJob(ctx context.Context, jobID int64) error {
	var candidates []TerminalPublicationCandidate
	err := repository.db.NewRaw(`
		SELECT o.id AS operation_id, o.attempt AS application_attempt,
		       o.river_job_id, COALESCE(j.state::text, 'missing') AS river_state
		FROM operation o
		LEFT JOIN river_job j ON j.id=o.river_job_id
		WHERE o.kind='publish_track_v1' AND o.state IN ('queued','running')
		  AND o.river_job_id=?
		  AND (j.id IS NULL OR j.state IN ('cancelled','discarded'))`, jobID).Scan(ctx, &candidates)
	if err != nil {
		return fmt.Errorf("find terminal publication for job %d: %w", jobID, err)
	}
	for _, candidate := range candidates {
		if _, err := repository.FailTerminalPublication(ctx, candidate); err != nil {
			return fmt.Errorf("recover terminal publication %s: %w", candidate.OperationID, err)
		}
	}
	return nil
}

// RecoverTerminalPublications catches up after LISTEN is established. Pages are
// bounded and ordered by immutable operation ID; the initial upper bound keeps
// concurrent admissions from extending the pass indefinitely.
func (repository *SetupManagerRepository) RecoverTerminalPublications(ctx context.Context) error {
	const batchSize = 100
	var upper uuid.UUID
	err := repository.db.NewRaw(`SELECT id FROM operation WHERE kind='publish_track_v1'
		ORDER BY id DESC LIMIT 1`).Scan(ctx, &upper)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("bound terminal publication catchup: %w", err)
	}
	cursor := uuid.Nil
	for {
		var candidates []TerminalPublicationCandidate
		err := repository.db.NewRaw(`
			SELECT o.id AS operation_id, o.attempt AS application_attempt,
			       o.river_job_id, COALESCE(j.state::text, 'missing') AS river_state
			FROM operation o
			LEFT JOIN river_job j ON j.id=o.river_job_id
			WHERE o.kind='publish_track_v1' AND o.state IN ('queued','running')
			  AND o.river_job_id IS NOT NULL AND o.id>? AND o.id<=?
			  AND (j.id IS NULL OR j.state IN ('cancelled','discarded'))
			ORDER BY o.id LIMIT ?`, cursor, upper, batchSize).Scan(ctx, &candidates)
		if err != nil {
			return fmt.Errorf("list terminal publications for catchup: %w", err)
		}
		for _, candidate := range candidates {
			if _, err := repository.FailTerminalPublication(ctx, candidate); err != nil {
				return fmt.Errorf("recover terminal publication %s: %w", candidate.OperationID, err)
			}
		}
		if len(candidates) < batchSize {
			return nil
		}
		cursor = candidates[len(candidates)-1].OperationID
	}
}

// FailTerminalPublication fails only the exact still-active application
// delivery captured by maintenance. It does not infer worker failure from a
// worker return, context cancellation, or process shutdown.
func (repository *SetupManagerRepository) FailTerminalPublication(ctx context.Context, candidate TerminalPublicationCandidate) (bool, error) {
	if candidate.OperationID == uuid.Nil || candidate.ApplicationAttempt < 1 || candidate.RiverJobID < 1 ||
		(candidate.RiverState != "cancelled" && candidate.RiverState != "discarded" && candidate.RiverState != "missing") {
		return false, errors.New("invalid terminal publication candidate")
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("fail terminal publication: lock output admission gate: %w", err)
		}
		var positionID uuid.UUID
		if err := tx.NewRaw(`SELECT position_id FROM track_publication_attempt WHERE operation_id=?`, candidate.OperationID).Scan(ctx, &positionID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("fail terminal publication: read attempt position: %w", err)
		}
		var lockedPosition uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=? FOR UPDATE`, positionID).Scan(ctx, &lockedPosition); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("fail terminal publication: lock position: %w", err)
		}
		attempt := new(TrackPublicationAttempt)
		if err := tx.NewSelect().Model(attempt).Where("operation_id=?", candidate.OperationID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("fail terminal publication: lock attempt: %w", err)
		}
		operation := new(Operation)
		if err := tx.NewSelect().Model(operation).Where("id=?", candidate.OperationID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("fail terminal publication: lock operation: %w", err)
		}
		if operation.Kind != "publish_track_v1" || (operation.State != "queued" && operation.State != "running") ||
			operation.Attempt != candidate.ApplicationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != candidate.RiverJobID {
			return nil
		}
		var riverState string
		var riverAttempt int
		err := tx.NewRaw(`SELECT state,attempt FROM river_job WHERE id=? FOR UPDATE`, candidate.RiverJobID).Scan(ctx, &riverState, &riverAttempt)
		if errors.Is(err, sql.ErrNoRows) {
			riverState = "missing"
		} else if err != nil {
			return fmt.Errorf("fail terminal publication: lock River job: %w", err)
		}
		if riverState != candidate.RiverState || (riverState != "cancelled" && riverState != "discarded" && riverState != "missing") {
			return nil
		}
		stage, safeError := "failed", failedPublicationDeliveryError
		var permittedRiverAttempt int
		err = tx.NewRaw(`SELECT river_attempt FROM publication_prepared_install_permit WHERE operation_id=?
			UNION ALL SELECT CASE WHEN recovery_river_job_id IS NULL THEN river_attempt ELSE 1 END
				FROM publication_ordinary_install_permit WHERE operation_id=?`, candidate.OperationID, candidate.OperationID).
			Scan(ctx, &permittedRiverAttempt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("fail terminal publication: read pending native install: %w", err)
		}
		if err == nil {
			// A terminal River row does not establish whether the rename ran.
			// Give the retained delivery one more chance to acquire the native
			// lease and inspect the receipt. Never discard the permit or rearm
			// endlessly when the target evidence is ambiguous.
			if retrier, ok := repository.riverInserter.(RiverRetrier); ok && riverState != "missing" && riverAttempt == permittedRiverAttempt {
				job, err := retrier.JobRetryTx(ctx, tx.Tx, candidate.RiverJobID)
				if err != nil {
					return fmt.Errorf("rearm publication installation for recovery: %w", err)
				}
				if job == nil || job.ID != candidate.RiverJobID || string(job.State) != "available" {
					return errors.New("publication installation recovery delivery was not rearmed")
				}
				return nil
			}
			stage, safeError = "native_install_recovery_required", pendingNativeInstallRecoveryError
		}
		result, err := tx.NewRaw(`UPDATE operation SET state='failed',stage=?,safe_error=?,finished_at=now(),updated_at=now()
			WHERE id=? AND kind='publish_track_v1' AND state IN ('queued','running') AND attempt=? AND river_job_id=?`,
			stage, safeError, candidate.OperationID, candidate.ApplicationAttempt, candidate.RiverJobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail terminal publication: update operation: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("fail terminal publication: inspect operation update: %w", err)
		}
		changed = rows == 1
		if changed {
			if riverState != "missing" {
				if err := snapshotTerminalPublicationDiagnosticTx(ctx, tx, candidate, riverState); err != nil {
					return err
				}
			}
			// A newer reconciliation request may have arrived while this
			// delivery was still active and therefore not yet supersedable.
			return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// The terminal job is already locked. Never borrow output from an earlier
// execution of the same job, or lock/snapshot a job on an unverified route.
func snapshotTerminalPublicationDiagnosticTx(ctx context.Context, tx bun.Tx, candidate TerminalPublicationCandidate, riverState string) error {
	stamp := deliverydiagnostic.ExecutionStamp{JobID: candidate.RiverJobID}
	var attemptedAt sql.NullTime
	var raw []byte
	err := tx.Tx.QueryRowContext(ctx, `SELECT delivery.attempt, delivery.attempted_at,
		COALESCE(delivery.metadata->'output','null'::jsonb)::text
		FROM operation op JOIN river_job delivery ON `+operationDiagnosticDeliveryMatch+`
		WHERE op.id=$1 AND op.attempt=$2 AND delivery.id=$3`,
		candidate.OperationID, candidate.ApplicationAttempt, candidate.RiverJobID).
		Scan(&stamp.Attempt, &attemptedAt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read terminal publication diagnostic: %w", err)
	}
	stamp.AttemptedAt = attemptedAt.Time
	if !stamp.Valid() {
		return nil
	}
	output, exact := deliverydiagnostic.DecodeOutput(raw, stamp.AttemptedAt, stamp.Attempt)
	facts := output.Facts
	switch {
	case riverState == "cancelled" && (!exact || !output.Cancelled):
		facts = deliverydiagnostic.Facts{Reason: "cancelled", Impact: deliverydiagnostic.ImpactCancelled}
	case riverState == "cancelled" && facts.Reason == "reason_unknown":
		facts.Reason = "cancelled"
	case !exact:
		return nil
	}
	_, err = saveOperationDiagnostic(ctx, tx.Tx,
		OperationDiagnosticOwner{OperationID: candidate.OperationID, OperationAttempt: candidate.ApplicationAttempt},
		stamp, facts, true, true, nil)
	return err
}
