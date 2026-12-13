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

var ErrPreparedPublicationInstallPending = errors.New("prepared publication installation is unresolved")

// PendingPreparedPublicationInstall reads the exact token for native inspection.
// The caller must own the candidate lease before checking its native evidence.
func (repository *SetupManagerRepository) PendingPreparedPublicationInstall(ctx context.Context, guard PublicationDeliveryGuard) (uuid.UUID, error) {
	var token uuid.UUID
	var matches bool
	err := repository.db.NewRaw(`SELECT token,operation_id=? AND epoch=? AND candidate_generation=?
		FROM publication_prepared_install_permit WHERE position_id=?`,
		guard.OperationID, guard.Epoch, guard.CandidateGeneration, guard.ExpectedPositionID).Scan(ctx, &token, &matches)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, err
	}
	if !matches {
		return uuid.Nil, ErrPreparedPublicationInstallPending
	}
	return token, nil
}

// AbortUnstartedPreparedPublicationInstall consumes a permit only after the
// service proves, under the candidate lease, that native installation did not
// happen. A later Begin still performs every fresh validation.
func (repository *SetupManagerRepository) AbortUnstartedPreparedPublicationInstall(ctx context.Context, guard PublicationDeliveryGuard, token uuid.UUID) error {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return err
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		attempt, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "abort unstarted prepared installation")
		if err != nil {
			return err
		}
		if !live || attempt.PreparedCandidate == nil || token == uuid.Nil ||
			attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory {
			return ErrPreparedPublicationInstallPending
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM publication_prepared_install_permit WHERE token=? AND operation_id=?
			AND position_id=? AND epoch=? AND candidate_generation=? AND candidate_receipt=?::jsonb`,
			token, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
			string(mustPublicationJSON(attempt.PreparedCandidate)))
		return exactlyOnePreparedPermit(res, err)
	})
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
func (repository *SetupManagerRepository) InstallPreparedPublicationCandidate(
	ctx context.Context,
	guard PublicationDeliveryGuard,
	result PublicationResult,
	install func(context.Context) error,
) (bool, error) {
	if repository == nil || repository.db == nil || install == nil {
		return false, errors.New("install prepared publication candidate: repository and native callback are required")
	}
	permit := &preparedPublicationInstall{token: uuid.New(), begin: true, recovering: result.PreparedCandidateRecovery}
	run := func(ctx context.Context) (bool, error) {
		applied := false
		err := repository.db.RunInTx(ctx, firstCandidateTransactionOptions(guard), func(ctx context.Context, tx bun.Tx) error {
			var err error
			applied, err = repository.settlePublicationResultTx(ctx, tx, guard, result, permit, nil)
			if err == nil && !applied {
				// Do not commit any partial settlement when a late check misses.
				return errPreparedPublicationInstallNotApplied
			}
			return err
		})
		if errors.Is(err, errPreparedPublicationInstallNotApplied) {
			return false, nil
		}
		return applied && err == nil, err
	}
	if began, err := run(ctx); err != nil || !began {
		return false, err
	}
	if err := install(ctx); err != nil {
		// Native errors can occur after rename. Only receipt-based inspection
		// may proceed; do not clear the permit or retry the rename.
		return false, fmt.Errorf("commit publication result: native prepared install: %w", err)
	}
	permit.begin = false
	result.PreparedCandidateRecovery = true
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return run(finishCtx)
}

var errPreparedPublicationInstallNotApplied = errors.New("prepared publication install was not applied")

// read runs with the position and attempt rows locked. Both the immutable
// candidate and the concrete result (including any cleanup evidence) must match.
func (permit *preparedPublicationInstall) read(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, attempt *TrackPublicationAttempt, result PublicationResult) error {
	var existing uuid.UUID
	var matches, owner, ordered bool
	err := tx.NewRaw(`SELECT token,
			operation_id=? AND epoch=? AND candidate_generation=? AND candidate_receipt=?::jsonb AND result_receipt=?::jsonb,
			application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=?,
			native_authorized
		FROM publication_prepared_install_permit WHERE position_id=? FOR UPDATE`,
		guard.OperationID, guard.Epoch, guard.CandidateGeneration,
		string(mustPublicationJSON(attempt.PreparedCandidate)), string(mustPublicationJSON(result)),
		guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken,
		guard.ExpectedPositionID).Scan(ctx, &existing, &matches, &owner, &ordered)
	if errors.Is(err, sql.ErrNoRows) {
		if !permit.begin {
			return ErrPreparedPublicationInstallPending
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !matches {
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

func (permit *preparedPublicationInstall) admit(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, attempt *TrackPublicationAttempt, result PublicationResult, scope publicationInstallScope) error {
	if attempt.PreparedCandidate.DirectoryName != guard.PreparedCandidateLeaseDirectory {
		return ErrPreparedPublicationInstallPending
	}
	if permit.existing {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO publication_prepared_install_permit
		(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,river_attempt,
		 claim_uuid,boot_uuid,delivery_token,native_authorized,candidate_receipt,result_receipt,install_scope)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?::jsonb,?::jsonb,?::jsonb)`,
		permit.token, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
		guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken,
		!permit.recovering, string(mustPublicationJSON(attempt.PreparedCandidate)), string(mustPublicationJSON(result)),
		string(mustPublicationJSON(scope)))
	return publicationInstallEndpointAdmissionError(err)
}

func (permit *preparedPublicationInstall) consume(ctx context.Context, tx bun.Tx, operationID uuid.UUID) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM publication_prepared_install_permit WHERE token=? AND operation_id=?`, permit.token, operationID)
	return exactlyOnePreparedPermit(res, err)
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
