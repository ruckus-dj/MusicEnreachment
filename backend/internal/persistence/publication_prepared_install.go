package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/uptrace/bun"
)

var ErrPreparedPublicationInstallPending = errors.New("prepared publication installation is unresolved")

const preparedInstallResolutionTimeout = 5 * time.Second

type preparedInstallTransaction func(context.Context, *sql.TxOptions, func(context.Context, bun.Tx) error) error

// PendingPreparedPublicationInstall reads the exact token for native inspection.
// The caller must own the candidate lease before checking its native evidence.
func (repository *SetupManagerRepository) PendingPreparedPublicationInstall(ctx context.Context, guard PublicationDeliveryGuard) (uuid.UUID, error) {
	var token uuid.UUID
	var matches bool
	err := repository.db.NewRaw(`SELECT p.token, COALESCE(
		p.operation_id=? AND p.epoch=? AND p.candidate_generation=? AND p.native_authorized
		AND a.prepared_candidate=p.candidate_receipt AND a.prepared_candidate->>'directory_name'=?
		AND p.install_scope->>'Root'=a.prepared_candidate->>'output_path'
		AND p.install_scope #>> '{Target,PositionID}'=p.position_id::text
		AND p.install_scope #>> '{Target,RelativePath}'=a.prepared_candidate #>> '{result,Observation,relative_path}'
		AND p.install_scope #>> '{Target,RelativePath}'=p.result_receipt #>> '{Observation,relative_path}', false)
		FROM publication_prepared_install_permit p
		LEFT JOIN track_publication_attempt a ON a.operation_id=p.operation_id AND a.position_id=p.position_id
			AND a.epoch=p.epoch AND a.candidate_generation=p.candidate_generation
		WHERE p.position_id=?`,
		guard.OperationID, guard.Epoch, guard.CandidateGeneration, guard.PreparedCandidateLeaseDirectory,
		guard.ExpectedPositionID).Scan(ctx, &token, &matches)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, err
	}
	if !matches || token == uuid.Nil {
		return uuid.Nil, ErrPreparedPublicationInstallPending
	}
	return token, nil
}

// AbortUnstartedPreparedPublicationInstall consumes a permit only after the
// service proves, under the candidate lease, that native installation did not
// happen. A later Begin still performs every fresh validation.
func (repository *SetupManagerRepository) AbortUnstartedPreparedPublicationInstall(ctx context.Context, guard PublicationDeliveryGuard, token uuid.UUID) error {
	return repository.abortUnstartedPreparedPublicationInstall(ctx, guard, token, nil, repository.db.RunInTx)
}

func (repository *SetupManagerRepository) abortUnstartedPreparedPublicationInstall(
	ctx context.Context,
	guard PublicationDeliveryGuard,
	token uuid.UUID,
	freshResult *PublicationResult,
	runInTx preparedInstallTransaction,
) error {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return err
	}
	readyToCommit := false
	err := runInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		delivery, err := readLivePublicationDelivery(ctx, tx, guard, "abort unstarted prepared installation", true)
		if err != nil {
			return err
		}
		if delivery == nil || delivery.preparedRow == nil || delivery.ordinaryRow != nil || token == uuid.Nil {
			return ErrPreparedPublicationInstallPending
		}
		attempt := &delivery.Attempt
		if attempt.PreparedCandidate == nil || attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory {
			return ErrPreparedPublicationInstallPending
		}
		query := `DELETE FROM publication_prepared_install_permit p WHERE token=? AND operation_id=?
			AND position_id=? AND epoch=? AND candidate_generation=? AND native_authorized AND candidate_receipt=?::jsonb
			AND to_jsonb(p)=?::jsonb
			AND install_scope->>'Root'=? AND install_scope #>> '{Target,PositionID}'=position_id::text
			AND install_scope #>> '{Target,RelativePath}'=?
			AND install_scope #>> '{Target,RelativePath}'=result_receipt #>> '{Observation,relative_path}'`
		args := []any{token, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
			string(mustPublicationJSON(attempt.PreparedCandidate)), delivery.preparedRow, attempt.PreparedCandidate.OutputPath,
			attempt.PreparedCandidate.Result.Observation.RelativePath}
		if freshResult != nil {
			// A callback refusal proves non-mutation only for this delivery's
			// exact fresh authorization, not a permit from a previous delivery.
			query += ` AND result_receipt=?::jsonb AND application_attempt=? AND river_job_id=? AND river_attempt=?
				AND claim_uuid=? AND boot_uuid=? AND delivery_token=?`
			args = append(args, string(mustPublicationJSON(*freshResult)), guard.ApplicationAttempt,
				guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err := releasePreparedInstallEndpoints(ctx, tx, guard, res, err); err != nil {
			return err
		}
		// Match finish's permit-before-attempt write order. Any stale
		// delivery CAS below restores custody by rolling back the delete.
		delivery.preparedRow = nil
		if attempt.Phase == "exposing" {
			if err := delivery.writeAttempt(ctx, tx, `phase='preparing'`); err != nil {
				return errors.Join(ErrPreparedPublicationInstallPending, err)
			}
		}
		if err := delivery.writeRiver(ctx, tx, "install_aborted:"+token.String()); err != nil {
			return errors.Join(ErrPreparedPublicationInstallPending, err)
		}
		if err := checkPublicationInstallDeliveryWrite(ctx, tx, delivery); err != nil {
			return errors.Join(ErrPreparedPublicationInstallPending, err)
		}
		readyToCommit = true
		return nil
	})
	if err != nil && readyToCommit {
		// In particular, absence is not a new admit acknowledgment. Keep the
		// candidate, and let a later delivery prove and order any new install.
		return repository.unresolvedPreparedInstall(ctx, guard, token, "abort", err)
	}
	return err
}

// preparedPublicationInstall carries the exact database permit across the
// transaction-free native callback. A recovered permit permits inspection only.
type preparedPublicationInstall struct {
	token      uuid.UUID
	begin      bool
	recovering bool
	ordered    bool
	existing   bool
}

// InstallPreparedPublicationCandidate validates and durably admits an exact
// prepared result, runs the native callback outside a database transaction, and
// settles or retains the permit. The caller must own the candidate's native
// lease throughout and must only verify (never rename) a recovery result.
// The callback may report RefusedBeforeMutation only when the primitive or
// a check before invoking it definitively establishes that no mutation ran.
func (repository *SetupManagerRepository) InstallPreparedPublicationCandidate(
	ctx context.Context,
	guard PublicationDeliveryGuard,
	result PublicationResult,
	install func(context.Context) error,
) (bool, error) {
	if repository == nil || repository.db == nil || install == nil {
		return false, errors.New("install prepared publication candidate: repository and native callback are required")
	}
	return repository.installPreparedPublicationCandidate(ctx, guard, result, install, repository.db.RunInTx)
}

func (repository *SetupManagerRepository) installPreparedPublicationCandidate(
	ctx context.Context,
	guard PublicationDeliveryGuard,
	result PublicationResult,
	install func(context.Context) error,
	runInTx preparedInstallTransaction,
) (_ bool, resultErr error) {
	defer func() {
		if errors.Is(resultErr, ErrPreparedPublicationInstallPending) {
			resultErr = filedecision.WithKind(resultErr, filedecision.RecoveryRequired)
		}
	}()
	permit := &preparedPublicationInstall{token: uuid.New(), begin: true, recovering: result.PreparedCandidateRecovery}
	run := func(ctx context.Context) (readyToCommit bool, err error) {
		// File-scope and delivery checks after the conditional writes must
		// observe changes committed while the writes waited.
		err = runInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
			applied, err := repository.settlePublicationResultTx(ctx, tx, guard, result, permit, nil)
			if err == nil && !applied {
				// Do not commit any partial settlement when a late check misses.
				return errPreparedPublicationInstallNotApplied
			}
			readyToCommit = err == nil
			return err
		})
		if errors.Is(err, errPreparedPublicationInstallNotApplied) {
			return false, nil
		}
		return readyToCommit, err
	}
	if began, err := run(ctx); err != nil {
		if began {
			// A rediscovered token is inspection evidence, never authority to
			// invoke the callback for a new rename.
			return false, repository.unresolvedPreparedInstall(ctx, guard, permit.token, "admit", err)
		}
		return false, err
	} else if !began {
		return false, nil
	}
	if err := install(ctx); err != nil {
		nativeErr := fmt.Errorf("commit publication result: native prepared install: %w", err)
		if !permit.recovering && !permit.existing && filedecision.KindOf(err) == filedecision.RefusedBeforeMutation {
			abortErr := repository.abortUnstartedPreparedPublicationInstall(ctx, guard, permit.token, &result, runInTx)
			if abortErr == nil {
				return false, nativeErr
			}
			return false, errors.Join(ErrPreparedPublicationInstallPending, nativeErr,
				fmt.Errorf("abort refused prepared publication installation: %w", abortErr))
		}
		// Possible mutation and failed recovery inspection retain the exact
		// permit. No callback error authorizes another rename.
		return false, errors.Join(ErrPreparedPublicationInstallPending, nativeErr)
	}
	permit.begin = false
	result.PreparedCandidateRecovery = true
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), preparedInstallResolutionTimeout)
	finished, err := run(finishCtx)
	cancel()
	if err == nil {
		if finished {
			return true, nil
		}
		return false, ErrPreparedPublicationInstallPending
	}
	if !finished {
		return false, errors.Join(ErrPreparedPublicationInstallPending, err)
	}
	// A returned COMMIT error is not proof of rollback. Only the exact
	// succeeded operation and CURRENT projection establish settlement.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), preparedInstallResolutionTimeout)
	defer cancel()
	var settled bool
	readErr := repository.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM operation o JOIN track_publication p ON p.position_id=?
		WHERE o.id=? AND o.state='succeeded' AND p.epoch=? AND p.generation=?
			AND p.relative_path=? AND p.ownership=?::jsonb
			AND NOT EXISTS (SELECT 1 FROM publication_prepared_install_permit i WHERE i.token=?)
	)`, guard.ExpectedPositionID, guard.OperationID, guard.Epoch, guard.CandidateGeneration,
		result.Observation.RelativePath, string(mustPublicationJSON(result.InstalledOwnership)), permit.token).Scan(readCtx, &settled)
	if readErr == nil && settled {
		return true, nil
	}
	return false, fmt.Errorf("finish prepared publication installation: commit outcome unknown: %w",
		errors.Join(ErrPreparedPublicationInstallPending, err, readErr))
}

func (repository *SetupManagerRepository) unresolvedPreparedInstall(ctx context.Context, guard PublicationDeliveryGuard, token uuid.UUID, action string, err error) error {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), preparedInstallResolutionTimeout)
	defer cancel()
	pending, readErr := repository.PendingPreparedPublicationInstall(readCtx, guard)
	if readErr == nil && pending == token {
		return fmt.Errorf("%s prepared publication installation: exact permit retained: %w",
			action, errors.Join(ErrPreparedPublicationInstallPending, err))
	}
	return fmt.Errorf("%s prepared publication installation: commit outcome unknown: %w",
		action, errors.Join(ErrPreparedPublicationInstallPending, err, readErr))
}

var errPreparedPublicationInstallNotApplied = errors.New("prepared publication install was not applied")

// Both the immutable candidate and the concrete result (including any cleanup
// evidence) must match. Rediscovery authorizes inspection only.
func (permit *preparedPublicationInstall) read(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, attempt *TrackPublicationAttempt, result PublicationResult) error {
	var existing uuid.UUID
	var matches, owner, ordered bool
	err := tx.NewRaw(`SELECT token,
			operation_id=? AND epoch=? AND candidate_generation=? AND candidate_receipt=?::jsonb AND result_receipt=?::jsonb,
			application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=?,
			native_authorized
		FROM publication_prepared_install_permit WHERE position_id=?`,
		guard.OperationID, guard.Epoch, guard.CandidateGeneration,
		string(mustPublicationJSON(attempt.PreparedCandidate)), string(mustPublicationJSON(result)),
		guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken,
		guard.ExpectedPositionID).Scan(ctx, &existing, &matches, &owner, &ordered)
	if errors.Is(err, sql.ErrNoRows) {
		if !permit.begin || permit.recovering {
			return ErrPreparedPublicationInstallPending
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !matches || !ordered || existing == uuid.Nil ||
		attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory {
		return ErrPreparedPublicationInstallPending
	}
	if !permit.begin {
		if permit.token != existing || !permit.recovering && !owner {
			return ErrPreparedPublicationInstallPending
		}
	} else if !permit.recovering {
		return ErrPreparedPublicationInstallPending
	}
	// A successor can inspect the identical receipt while holding the same
	// native lease and its own live claim; it cannot reissue native authority.
	permit.token = existing
	permit.ordered = ordered
	permit.existing = true
	return nil
}

func (permit *preparedPublicationInstall) checkScope(ctx context.Context, tx bun.Tx, operationID uuid.UUID, scope publicationInstallScope) error {
	if !permit.existing {
		return nil
	}
	var matches bool
	err := tx.NewRaw(`SELECT install_scope=?::jsonb FROM publication_prepared_install_permit WHERE token=? AND operation_id=?`,
		string(mustPublicationJSON(scope)), permit.token, operationID).Scan(ctx, &matches)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !matches {
		return ErrPreparedPublicationInstallPending
	}
	return err
}

func (permit *preparedPublicationInstall) admit(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, attempt *TrackPublicationAttempt,
	result PublicationResult, scope publicationInstallScope, delivery *publicationDeliverySnapshot,
) error {
	if permit.existing {
		if err := checkPublicationInstallDeliveryWrite(ctx, tx, delivery); err != nil {
			return errors.Join(ErrPreparedPublicationInstallPending, err)
		}
		return checkPublicationInstallFileScope(ctx, tx, delivery, scope)
	}
	if permit.recovering || attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory {
		return ErrPreparedPublicationInstallPending
	}
	if err := beginPublicationInstallWrite(ctx, tx, delivery, permit.token); err != nil {
		return err
	}
	var written string
	if err := tx.NewRaw(`INSERT INTO publication_prepared_install_permit
		(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,river_attempt,
		 claim_uuid,boot_uuid,delivery_token,native_authorized,candidate_receipt,result_receipt,install_scope)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?::jsonb,?::jsonb,?::jsonb)
		ON CONFLICT DO NOTHING RETURNING to_jsonb(publication_prepared_install_permit)::text`,
		permit.token, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
		guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken,
		true, string(mustPublicationJSON(attempt.PreparedCandidate)), string(mustPublicationJSON(result)),
		string(mustPublicationJSON(scope))).Scan(ctx, &written); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPreparedPublicationInstallPending
		}
		return err
	}
	if err := insertPublicationInstallEndpoints(ctx, tx, guard.Epoch, guard.OperationID, "prepared", scope); err != nil {
		return err
	}
	delivery.preparedRow = &written
	if err := checkPublicationInstallDeliveryWrite(ctx, tx, delivery); err != nil {
		return err
	}
	return checkPublicationInstallFileScope(ctx, tx, delivery, scope)
}

func (permit *preparedPublicationInstall) consume(
	ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, attempt *TrackPublicationAttempt, result PublicationResult, scope publicationInstallScope,
) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM publication_prepared_install_permit
		WHERE token=? AND operation_id=? AND position_id=? AND epoch=? AND candidate_generation=?
		AND native_authorized AND candidate_receipt=?::jsonb AND result_receipt=?::jsonb AND install_scope=?::jsonb
		AND (? OR (application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=?))`,
		permit.token, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
		string(mustPublicationJSON(attempt.PreparedCandidate)), string(mustPublicationJSON(result)), string(mustPublicationJSON(scope)),
		permit.recovering, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken)
	return releasePreparedInstallEndpoints(ctx, tx, guard, res, err)
}

func releasePreparedInstallEndpoints(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, res sql.Result, err error) error {
	if err := exactlyOnePreparedPermit(res, err); err != nil {
		return err
	}
	return deletePublicationInstallEndpoints(ctx, tx, guard.Epoch, guard.OperationID, "prepared")
}

func exactlyOnePreparedPermit(res sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("consume prepared publication installation permit: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrPreparedPublicationInstallPending
	}
	return nil
}
