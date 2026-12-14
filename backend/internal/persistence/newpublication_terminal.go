package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

const failedPublicationDeliveryError = "Publication delivery was cancelled or discarded before completion. Retry the publication to continue."
const incompletePublicationDeliveryError = "Publication delivery ended without recording an outcome. Retry the publication to continue."
const pendingNativeInstallRecoveryError = "The file installation was interrupted. Retry to inspect and recover the reserved file without overwriting an unrelated file."

// These are the only job kind/queue pairs that can own a publication
// operation. The operation's current binding and the complete job arguments
// must also agree; a terminal row reached by ID alone is not delivery proof.
const terminalPublicationDeliveryRoute = `(
	(j.kind='publish_track_v1' AND j.queue IN ('publication','publication-preparation'))
	OR (j.kind='prepare_publication_assets_v1' AND j.queue='provider-lrclib')
)`

const terminalPublicationCandidates = `
	SELECT o.id AS operation_id, o.attempt AS application_attempt,
	       o.river_job_id, COALESCE(j.state::text, 'missing') AS river_state
	FROM operation o
	LEFT JOIN river_job j ON j.id=o.river_job_id
	WHERE o.kind='publish_track_v1' AND o.state IN ('queued','running')
	  AND o.river_job_id IS NOT NULL
	  AND (j.id IS NULL OR (j.state IN ('cancelled','discarded','completed')
	    AND ` + terminalPublicationDeliveryRoute + `
	    AND j.args=jsonb_build_object('operation_id',o.id::text)))`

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
// deliveries whose registered River job is terminal or missing.
func (repository *SetupManagerRepository) ListTerminalPublicationCandidates(ctx context.Context, limit int) ([]TerminalPublicationCandidate, error) {
	if limit < 1 || limit > 500 {
		return nil, errors.New("terminal publication candidate limit must be between 1 and 500")
	}
	var candidates []TerminalPublicationCandidate
	err := repository.db.NewRaw(terminalPublicationCandidates+`
		ORDER BY o.updated_at, o.id LIMIT ?`, limit).Scan(ctx, &candidates)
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
	err := repository.db.NewRaw(terminalPublicationCandidates+`
		AND o.river_job_id=? ORDER BY o.id`, jobID).Scan(ctx, &candidates)
	if err != nil {
		return fmt.Errorf("find terminal publication for job %d: %w", jobID, err)
	}
	return repository.recoverTerminalPublicationCandidates(ctx, candidates)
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
	var recoverErr error
	for {
		var candidates []TerminalPublicationCandidate
		err := repository.db.NewRaw(terminalPublicationCandidates+`
			AND o.id>? AND o.id<=? ORDER BY o.id LIMIT ?`, cursor, upper, batchSize).Scan(ctx, &candidates)
		if err != nil {
			return errors.Join(recoverErr, fmt.Errorf("list terminal publications for catchup: %w", err))
		}
		recoverErr = errors.Join(recoverErr, repository.recoverTerminalPublicationCandidates(ctx, candidates))
		if len(candidates) < batchSize {
			return recoverErr
		}
		cursor = candidates[len(candidates)-1].OperationID
	}
}

func (repository *SetupManagerRepository) recoverTerminalPublicationCandidates(ctx context.Context, candidates []TerminalPublicationCandidate) error {
	var recoverErr error
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return errors.Join(recoverErr, err)
		}
		if _, err := repository.FailTerminalPublication(ctx, candidate); err != nil {
			recoverErr = errors.Join(recoverErr, fmt.Errorf("recover terminal publication %s: %w", candidate.OperationID, err))
		}
	}
	return recoverErr
}

// FailTerminalPublication settles only the exact still-active application
// delivery captured by maintenance, restoring eligible missing jobs first.
// The return value reports terminal settlement, not redelivery.
func (repository *SetupManagerRepository) FailTerminalPublication(ctx context.Context, candidate TerminalPublicationCandidate) (bool, error) {
	if candidate.OperationID == uuid.Nil || candidate.ApplicationAttempt < 1 || candidate.RiverJobID < 1 ||
		(candidate.RiverState != "cancelled" && candidate.RiverState != "discarded" &&
			candidate.RiverState != "missing" && candidate.RiverState != "completed") {
		return false, errors.New("invalid terminal publication candidate")
	}
	changed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("fail terminal publication: lock output admission gate: %w", err)
		}
		var epoch uuid.UUID
		if candidate.RiverState == "missing" && repository.riverInserter != nil {
			if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR SHARE`).
				Scan(ctx, &epoch); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("restore missing publication: lock namespace epoch: %w", err)
			}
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
			operation.Attempt != candidate.ApplicationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != candidate.RiverJobID ||
			attempt.PositionID != positionID {
			return nil
		}
		// Business completion and handoff update the operation atomically.
		// An exact owner that remains active after River completed has no
		// recorded outcome; completion is not proof its claim is quiescent.
		var riverState string
		var riverAttempt int
		var matchingDelivery, installerJob bool
		err := tx.NewRaw(`SELECT j.state,j.attempt,
			`+terminalPublicationDeliveryRoute+` AND j.args=jsonb_build_object('operation_id',?::text),
			j.kind=? AND j.queue=?
			FROM river_job j WHERE j.id=? FOR UPDATE`, candidate.OperationID.String(),
			(publication.TrackArgs{}).Kind(), publication.Queue, candidate.RiverJobID).
			Scan(ctx, &riverState, &riverAttempt, &matchingDelivery, &installerJob)
		if errors.Is(err, sql.ErrNoRows) {
			riverState = "missing"
		} else if err != nil {
			return fmt.Errorf("fail terminal publication: lock River job: %w", err)
		} else if !matchingDelivery {
			return nil
		}
		if riverState != candidate.RiverState {
			return nil
		}
		if riverState == "missing" && epoch != uuid.Nil {
			restored, err := restoreMissingPublicationDeliveryTx(ctx, tx, repository.riverInserter, epoch, operation, attempt)
			if err != nil {
				return fmt.Errorf("restore missing publication delivery: %w", err)
			}
			if restored {
				return nil
			}
		}
		stage, safeError := "failed", failedPublicationDeliveryError
		if riverState == "completed" || riverState == "missing" {
			safeError = incompletePublicationDeliveryError
		}
		pending, rearmed, err := repository.recoverTerminalPublicationInstallTx(ctx, tx, candidate, attempt, riverAttempt, installerJob)
		if err != nil || rearmed {
			return err
		}
		if pending {
			stage, safeError = "native_install_recovery_required", pendingNativeInstallRecoveryError
		}
		err = tx.NewRaw(operationWriteReturningSQL(`UPDATE operation SET state='failed',stage=?,safe_error=?,finished_at=now(),updated_at=now()
			WHERE id=? AND kind='publish_track_v1' AND state IN ('queued','running') AND attempt=? AND river_job_id=?`, "finished_at, id", "finished_at"), stage, safeError, candidate.OperationID, candidate.ApplicationAttempt, candidate.RiverJobID).
			Scan(ctx, &operation.FinishedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("fail terminal publication: update operation: %w", err)
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, candidate.OperationID); err != nil {
			return fmt.Errorf("fail terminal publication: %w", err)
		}
		changed = true
		operation.State, operation.Stage, operation.SafeError = "failed", stage, &safeError
		if err := recordScanPipelinePublicationManual(ctx, tx, attempt, operation); err != nil {
			return err
		}
		if riverState != "missing" {
			if err := snapshotTerminalPublicationDiagnosticTx(ctx, tx, candidate, riverState); err != nil {
				return err
			}
		}
		// A newer reconciliation request may have arrived while this
		// delivery was still active and therefore not yet supersedable.
		return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// A terminal row is not evidence that the file stayed private. An exact permit
// can grant one automatic redelivery into the native lease/inspection path;
// every other disposition retains the permit, claim, and holds for recovery.
func (repository *SetupManagerRepository) recoverTerminalPublicationInstallTx(ctx context.Context, tx bun.Tx,
	candidate TerminalPublicationCandidate, attempt *TrackPublicationAttempt, riverAttempt int, installerJob bool,
) (pending, rearmed bool, err error) {
	var permits []struct {
		Token     uuid.UUID
		Rearmable bool
		Prepared  bool
	}
	if err := tx.NewRaw(`SELECT token, true AS prepared,
			application_attempt=? AND position_id=? AND epoch=? AND candidate_generation=?
			AND river_job_id=? AND river_attempt=? AND NOT automatic_recovery_rearmed AS rearmable
		FROM publication_prepared_install_permit WHERE operation_id=?
		UNION ALL
		SELECT token, false AS prepared,
			application_attempt=? AND position_id=? AND epoch=? AND candidate_generation=?
			AND COALESCE(recovery_river_job_id,river_job_id)=?
			AND CASE WHEN recovery_river_job_id IS NULL THEN river_attempt ELSE 1 END=?
			AND NOT automatic_recovery_rearmed AS rearmable
		FROM publication_ordinary_install_permit WHERE operation_id=?`,
		candidate.ApplicationAttempt, attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration,
		candidate.RiverJobID, riverAttempt, candidate.OperationID,
		candidate.ApplicationAttempt, attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration,
		candidate.RiverJobID, riverAttempt, candidate.OperationID).Scan(ctx, &permits); err != nil {
		return false, false, fmt.Errorf("fail terminal publication: read pending native install: %w", err)
	}
	retrier, ok := repository.riverInserter.(RiverRetrier)
	if len(permits) != 1 || !permits[0].Rearmable || !installerJob || !ok {
		return len(permits) > 0, false, nil
	}
	permit := permits[0]
	job, err := retrier.JobRetryTx(ctx, tx.Tx, candidate.RiverJobID)
	if err != nil {
		return true, false, fmt.Errorf("rearm publication installation for recovery: %w", err)
	}
	if job == nil || job.ID != candidate.RiverJobID || string(job.State) != "available" {
		return true, false, errors.New("publication installation recovery delivery was not rearmed")
	}
	query := `UPDATE publication_ordinary_install_permit SET automatic_recovery_rearmed=true
		WHERE token=? AND operation_id=? AND application_attempt=? AND position_id=? AND epoch=? AND candidate_generation=?
		AND COALESCE(recovery_river_job_id,river_job_id)=?
		AND (CASE WHEN recovery_river_job_id IS NULL THEN river_attempt ELSE 1 END)=? AND NOT automatic_recovery_rearmed`
	if permit.Prepared {
		query = `UPDATE publication_prepared_install_permit SET automatic_recovery_rearmed=true
			WHERE token=? AND operation_id=? AND application_attempt=? AND position_id=? AND epoch=? AND candidate_generation=?
			AND river_job_id=? AND river_attempt=? AND NOT automatic_recovery_rearmed`
	}
	result, err := tx.ExecContext(ctx, query, permit.Token, candidate.OperationID, candidate.ApplicationAttempt,
		attempt.PositionID, attempt.Epoch, attempt.CandidateGeneration, candidate.RiverJobID, riverAttempt)
	if err != nil {
		return true, false, fmt.Errorf("record automatic publication installation recovery: %w", err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		return true, false, errors.Join(err, errors.New("automatic publication installation recovery budget was not recorded"))
	}
	return true, true, nil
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
