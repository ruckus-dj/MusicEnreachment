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
// that method checks it again when changing state.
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
// maintenance sweep. The conditional write in FailTerminalPublication rechecks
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
		snapshot, err := readMissingPublicationDelivery(ctx, tx, candidate.OperationID)
		if err != nil || snapshot == nil {
			return err
		}
		operation, attempt := &snapshot.operation, &snapshot.attempt
		if operation.Kind != "publish_track_v1" || (operation.State != "queued" && operation.State != "running") ||
			operation.Attempt != candidate.ApplicationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != candidate.RiverJobID {
			return nil
		}
		// Business completion and handoff update the operation atomically.
		// An exact owner that remains active after River completed has no
		// recorded outcome; completion is not proof its claim is quiescent.
		job, err := readPublicationRetryJob(ctx, tx, operation.ID, candidate.RiverJobID)
		if err != nil {
			return err
		}
		riverState := job.State
		track := job.Kind == (publication.TrackArgs{}).Kind() && (job.Queue == publication.Queue || job.Queue == publication.PreparationQueue)
		assets := job.Kind == (publication.AssetsArgs{}).Kind() && job.Queue == publication.AssetsQueue
		if riverState != candidate.RiverState || riverState != "missing" && (!job.ArgsMatch || !track && !assets) {
			return nil
		}
		if riverState == "missing" {
			restored, err := snapshot.restore(ctx, tx, repository.riverInserter)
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
		pending, rearmed, err := repository.recoverTerminalPublicationInstallTx(ctx, tx, candidate, attempt, job)
		if err != nil {
			return err
		}
		if rearmed {
			var current bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation o JOIN track_publication_attempt a ON a.operation_id=o.id
				WHERE o.id=? AND to_jsonb(o)=?::jsonb AND to_jsonb(a)=?::jsonb)`,
				operation.ID, snapshot.operationRow, snapshot.attemptRow).Scan(ctx, &current); err != nil {
				return err
			}
			if !current {
				return errPublicationDeliveryChanged
			}
			return nil
		}
		if pending {
			stage, safeError = "native_install_recovery_required", pendingNativeInstallRecoveryError
		}
		err = tx.NewRaw(operationWriteReturningSQL(`UPDATE operation SET state='failed',stage=?,safe_error=?,finished_at=now(),updated_at=now()
			WHERE id=? AND to_jsonb(operation)=?::jsonb AND EXISTS (
				SELECT 1 FROM track_publication_attempt a JOIN release_track p ON p.id=a.position_id
				WHERE a.operation_id=operation.id AND to_jsonb(a)=?::jsonb)`, "finished_at, updated_at, id", "finished_at, updated_at"),
			stage, safeError, candidate.OperationID, snapshot.operationRow, snapshot.attemptRow).
			Scan(ctx, &operation.FinishedAt, &operation.UpdatedAt)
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
			if err := snapshotTerminalPublicationDiagnosticTx(ctx, tx, candidate, job); err != nil {
				return err
			}
		} else if current, err := readPublicationRetryJob(ctx, tx, operation.ID, candidate.RiverJobID); err != nil {
			return err
		} else if current.State != "missing" {
			return errPublicationDeliveryChanged
		}
		var sameAttempt bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM track_publication_attempt a
			WHERE operation_id=? AND to_jsonb(a)=?::jsonb)`, operation.ID, snapshot.attemptRow).Scan(ctx, &sameAttempt); err != nil {
			return err
		}
		if !sameAttempt {
			return errPublicationDeliveryChanged
		}
		if !pending && attempt.IntentKind == "rewrite" {
			claim, err := readPublicationRetryClaim(ctx, tx, operation.ID)
			if err != nil {
				return err
			}
			failed := publicationRetrySnapshot{TrackPublicationAttempt: attempt, RetrySnapshot: snapshot.attemptRow}
			if released, err := failed.releaseStaleLyricsRetry(ctx, tx, operation, job, claim); err != nil || released {
				return err
			}
		}
		// A newer reconciliation request may have arrived while this
		// delivery was still active and therefore not yet supersedable.
		return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
	})
	if errors.Is(err, errPublicationDeliveryChanged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return changed, nil
}

// A prepared reply and a private execution start do not authorize a rename.
// Retire only an unclaimed lookup or a proven returned writer without install evidence.
func (snapshot *publicationRetrySnapshot) releaseStaleLyricsRetry(ctx context.Context, tx bun.Tx,
	operation *Operation, job publicationRetryJob, claim publicationRetryClaim,
) (bool, error) {
	attempt := snapshot.TrackPublicationAttempt
	if attempt.Phase == "queued" {
		if claim.RetrySnapshot != "" {
			return false, nil
		}
	} else if attempt.Phase != "preparing" || !claim.quiescentFor(operation.Attempt, attempt.Epoch, job) {
		return false, nil
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil || input.AutomaticLyricsRetry == nil || !recoverableMissingRewriteDelivery(attempt, input) {
		return false, nil
	}
	if job.State != "missing" {
		assets := job.Kind == (publication.AssetsArgs{}).Kind() && job.Queue == publication.AssetsQueue
		track := job.Kind == (publication.TrackArgs{}).Kind() && job.Queue == publication.Queue
		if attempt.PreparedLyrics == nil && !assets || attempt.PreparedLyrics != nil && !track {
			return false, nil
		}
	}
	retry := input.AutomaticLyricsRetry
	current, err := validatePublicationLyricsCurrentAuthority(ctx, tx, attempt.PositionID, retry.ExpectedMetadataRevision, retry.Desired)
	if err != nil {
		return false, err
	}
	if current {
		enabled, _, err := readPublicationLyricsPolicy(ctx, tx)
		if err != nil || enabled {
			return false, err
		}
	}
	previous := *operation
	operation.ToolsReadRequired = false
	if err := snapshot.updateOperation(ctx, tx, previous, operation, job, claim, nil, "tools_read_required"); err != nil {
		return false, err
	}
	if err := claim.delete(ctx, tx); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `WITH released AS (
		DELETE FROM track_publication_attempt WHERE operation_id=? AND to_jsonb(track_publication_attempt)=?::jsonb
		AND NOT EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id=?)
		AND `+publicationAttemptWithoutInstall+` RETURNING position_id) `+advanceReleasedOwnersSQL,
		attempt.OperationID, snapshot.RetrySnapshot, attempt.OperationID)
	if err := publicationRetryWrite(result, err, 1, "release stale lyrics retry"); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM operation_tool_read_hold WHERE operation_id=?`, attempt.OperationID); err != nil {
		return false, err
	}
	if err := validateSourceAnalysisOwnership(ctx, tx, attempt.OperationID); err != nil {
		return false, err
	}
	if err := releasePublicationStartNamespace(ctx, tx, attempt); err != nil {
		return false, err
	}
	return true, NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
}

// A terminal row is not evidence that the file stayed private. An exact permit
// can grant one automatic redelivery into the native lease/inspection path;
// every other disposition retains the permit, claim, and holds for recovery.
func (repository *SetupManagerRepository) recoverTerminalPublicationInstallTx(ctx context.Context, tx bun.Tx,
	candidate TerminalPublicationCandidate, attempt *TrackPublicationAttempt, job publicationRetryJob,
) (pending, rearmed bool, err error) {
	riverAttempt := job.Attempt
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
	_, ok := repository.riverInserter.(RiverRetrier)
	if len(permits) != 1 || !permits[0].Rearmable || job.Queue != publication.Queue || !ok {
		return len(permits) > 0, false, nil
	}
	permit := permits[0]
	if err := job.rearm(ctx, tx, candidate.OperationID); err != nil {
		return true, false, fmt.Errorf("rearm publication installation for recovery: %w", err)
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

// Acknowledge the exact terminal execution and obtain its diagnostic in
// the same write. An intervening retry invalidates the whole settlement.
func snapshotTerminalPublicationDiagnosticTx(ctx context.Context, tx bun.Tx, candidate TerminalPublicationCandidate, job publicationRetryJob) error {
	var raw []byte
	args := append([]any{candidate.ApplicationAttempt}, job.identity(candidate.OperationID)...)
	err := tx.NewRaw(`UPDATE river_job SET metadata=metadata || jsonb_build_object(
		'publication_terminal_receipt',jsonb_build_object('application_attempt',?::int,
		'state',state,'attempt',attempt,'attempted_at',attempted_at))
		WHERE `+publicationRetryJobIdentity+`
		RETURNING COALESCE(metadata->'output','null'::jsonb)::text`, args...).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return errPublicationDeliveryChanged
	}
	if err != nil {
		return fmt.Errorf("acknowledge terminal publication diagnostic: %w", err)
	}
	if job.AttemptedAt == nil {
		return nil
	}
	stamp := deliverydiagnostic.ExecutionStamp{JobID: candidate.RiverJobID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt}
	if !stamp.Valid() {
		return nil
	}
	output, exact := deliverydiagnostic.DecodeOutput(raw, stamp.AttemptedAt, stamp.Attempt)
	facts := output.Facts
	switch {
	case job.State == "cancelled" && (!exact || !output.Cancelled):
		facts = deliverydiagnostic.Facts{Reason: "cancelled", Impact: deliverydiagnostic.ImpactCancelled}
	case job.State == "cancelled" && facts.Reason == "reason_unknown":
		facts.Reason = "cancelled"
	case !exact:
		return nil
	}
	_, err = saveOperationDiagnostic(ctx, tx.Tx,
		OperationDiagnosticOwner{OperationID: candidate.OperationID, OperationAttempt: candidate.ApplicationAttempt},
		stamp, facts, true, true, nil)
	return err
}
