package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const (
	obsoleteOutputCleanupFailureStage = "cleanup"
	obsoleteOutputCleanupFailureSafe  = "obsolete publication output cleanup failed"
)

var (
	ErrRegisteredOutputPathChanged = errors.New("registered output path no longer matches the configured output")
	ErrRegisteredOutputChanged     = errors.New("registered output metadata changed")
	errStaleObsoleteOutputCleanup  = errors.New("obsolete output cleanup authority is stale")
)

// ReadObsoletePublicationOutputCleanup returns the live authority for a cleanup
// operation. A missing row means the authority has already been settled.
func (repository *SetupManagerRepository) ReadObsoletePublicationOutputCleanup(ctx context.Context, operationID uuid.UUID) (*ObsoletePublicationOutputCleanup, error) {
	row := new(ObsoletePublicationOutputCleanup)
	err := repository.db.NewSelect().Model(row).Where("operation_id = ?", operationID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read obsolete publication output cleanup: %w", err)
	}
	return row, nil
}

// ExecuteObsoletePublicationOutputCleanup fences the exact delivery, acquires
// endpoint custody and consumes the old namespace authority before calling
// remove. The callback is never invoked for stale or terminal deliveries.
// Callback failures and parked install dependencies retain failed authority.
// Only callback failures are returned after commit; a parked dependency has
// already settled this delivery without invoking remove.
func (repository *SetupManagerRepository) ExecuteObsoletePublicationOutputCleanup(
	ctx context.Context,
	operationID uuid.UUID,
	applicationAttempt int,
	riverJobID int64,
	remove func(context.Context, ObsoletePublicationOutputCleanup) error,
) (bool, error) {
	if remove == nil {
		return false, errors.New("execute obsolete publication output cleanup: remove callback is required")
	}
	var acquired bool
	var callbackErr error
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("execute obsolete publication output cleanup: lock output admission gate: %w", err)
		}
		operation := &Operation{ID: operationID, Kind: ObsoletePublicationOutputCleanupOperationKind, Attempt: applicationAttempt, RiverJobID: &riverJobID}
		row := new(ObsoletePublicationOutputCleanup)
		if err := tx.NewRaw(`SELECT o.operation_id,o.epoch,o.position_id,o.generation,o.relative_path,o.native_path,
			o.namespace_claim_id,o.file_size,o.modified_at,o.state,o.safe_error
			FROM obsolete_publication_output_cleanup o
			JOIN operation op ON op.id=o.operation_id
			JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=o.epoch
			WHERE o.operation_id=? AND o.state IN ('queued','running')
			AND op.kind=? AND op.attempt=? AND op.river_job_id=? AND op.state IN ('queued','running')`,
			operationID, operation.Kind, applicationAttempt, riverJobID).Scan(ctx, row); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("execute obsolete publication output cleanup: read authority: %w", err)
		}
		endpoint := publicationInstallEndpoint{PositionID: row.PositionID, RelativePath: row.RelativePath}
		if err := tx.NewRaw(`SELECT c.canonical_key FROM publication_namespace_claim c WHERE `+obsoletePublicationOutputClaimMatch,
			row.NamespaceClaimID, row.Epoch, row.RelativePath, row.PositionID).Scan(ctx, &endpoint.CanonicalKey); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("execute obsolete publication output cleanup: read namespace claim: %w", err)
		}
		conflict := readPublicationInstallEndpointConflictsTx(ctx, tx, row.Epoch, uuid.Nil, endpoint)
		if conflict != nil {
			ordinary := errors.Is(conflict, ErrOrdinaryPublicationInstallPending)
			prepared := errors.Is(conflict, ErrPreparedPublicationInstallPending)
			if !ordinary && !prepared {
				return fmt.Errorf("execute obsolete publication output cleanup: check native install custody: %w", conflict)
			}
			blocked, err := obsoleteOutputInstallBlock(ctx, tx, row.Epoch, endpoint)
			if err != nil {
				return err
			}
			if blocked != "" {
				return failObsoleteOutputCleanupTx(ctx, tx, operation, row, time.Now().UTC(), blocked)
			}
			return fmt.Errorf("execute obsolete publication output cleanup: wait for native install custody: %w", conflict)
		}
		now := time.Now().UTC()
		operation.State, operation.Stage, operation.StartedAt, operation.FinishedAt = "running", "cleanup", &now, nil
		operation.SafeError, operation.UpdatedAt = nil, now
		if err := updateObsoleteOutputCleanupOperation(ctx, tx, operation, "state", "stage", "started_at", "finished_at", "safe_error", "updated_at"); err != nil {
			return fmt.Errorf("execute obsolete publication output cleanup: mark running: %w", err)
		}
		// Position custody also excludes installers targeting a different path.
		if err := reservePublicationRemovalEndpoint(ctx, tx, row.Epoch, operationID, endpoint); err != nil {
			return fmt.Errorf("execute obsolete publication output cleanup: reserve native removal: %w", err)
		}
		// Retire the claim before unlinking, so neither another deleter nor a
		// new reservation can race the callback. Restore it on callback failure.
		if _, err := tx.ExecContext(ctx, `SAVEPOINT obsolete_output_retirement`); err != nil {
			return fmt.Errorf("execute obsolete publication output cleanup: start retirement: %w", err)
		}
		if err := retireObsoleteOutputCleanupAuthority(ctx, tx, row, endpoint.CanonicalKey); err != nil {
			return err
		}
		removal := *row
		removal.State, removal.SafeError = "running", nil
		acquired = true
		callbackErr = remove(ctx, removal)
		finished := time.Now().UTC()
		reason, safeError := obsoleteOutputCleanupCause(callbackErr)
		level := slog.LevelDebug
		if callbackErr != nil {
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "obsolete output cleanup filesystem step",
			"operation_id", operationID, "job_id", riverJobID, "application_attempt", applicationAttempt,
			"stage", "unlink", "reason", reason, "duration_ms", finished.Sub(now).Milliseconds())
		if callbackErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT obsolete_output_retirement`); err != nil {
				return fmt.Errorf("execute obsolete publication output cleanup: restore authority: %w", err)
			}
			if err := failObsoleteOutputCleanupTx(ctx, tx, operation, row, finished, safeError); err != nil {
				return err
			}
		} else {
			operation.State, operation.Stage, operation.FinishedAt, operation.SafeError, operation.UpdatedAt = "succeeded", "finished", &finished, nil, finished
			if err := updateObsoleteOutputCleanupOperation(ctx, tx, operation, "state", "stage", "finished_at", "safe_error", "updated_at"); err != nil {
				return fmt.Errorf("execute obsolete publication output cleanup: finish operation: %w", err)
			}
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM publication_install_endpoint
			WHERE epoch=? AND operation_id=? AND permit_kind=?`, row.Epoch, operationID, publicationRemovalEndpointKind)
		if err != nil {
			return fmt.Errorf("execute obsolete publication output cleanup: release removal endpoints: %w", err)
		}
		return requireRowsAffected(result, 3, "release obsolete output position, canonical and path endpoints")
	})
	if err != nil {
		if !acquired && errors.Is(err, errStaleObsoleteOutputCleanup) {
			return false, nil
		}
		return false, err
	}
	if acquired && callbackErr != nil {
		return true, fmt.Errorf("execute obsolete publication output cleanup: %w", callbackErr)
	}
	return acquired, nil
}

const obsoleteOutputCleanupAuthorityMatch = `operation_id=? AND epoch=? AND position_id=? AND generation=?
	AND relative_path=? AND native_path=? AND namespace_claim_id=? AND file_size=? AND modified_at=? AND state=?`

func obsoleteOutputCleanupAuthorityArgs(row *ObsoletePublicationOutputCleanup) []any {
	return []any{row.OperationID, row.Epoch, row.PositionID, row.Generation, row.RelativePath, row.NativePath,
		row.NamespaceClaimID, row.FileSize, row.ModifiedAt, row.State}
}

func retireObsoleteOutputCleanupAuthority(ctx context.Context, tx bun.Tx, row *ObsoletePublicationOutputCleanup, canonicalKey string) error {
	result, err := tx.ExecContext(ctx, `DELETE FROM obsolete_publication_output_cleanup WHERE `+obsoleteOutputCleanupAuthorityMatch,
		obsoleteOutputCleanupAuthorityArgs(row)...)
	if err := checkObsoleteOutputCleanupWrite(result, err); err != nil {
		return fmt.Errorf("execute obsolete publication output cleanup: retire authority: %w", err)
	}
	result, err = tx.ExecContext(ctx, `DELETE FROM publication_namespace_reservation r USING publication_namespace_claim c
		WHERE `+obsoletePublicationOutputClaimMatch+` AND c.canonical_key=? AND r.namespace_claim_id=c.id
		AND r.position_id=c.owner_position_id AND r.generation=?`+obsoletePublicationOutputUnprotected,
		row.NamespaceClaimID, row.Epoch, row.RelativePath, row.PositionID, canonicalKey, row.Generation)
	if err := checkObsoleteOutputCleanupWrite(result, err); err != nil {
		return fmt.Errorf("execute obsolete publication output cleanup: release reservation: %w", err)
	}
	rows, claimReused, err := execPublicationNamespaceClaimDML(ctx, tx, `DELETE FROM publication_namespace_claim c
		WHERE `+obsoletePublicationOutputClaimMatch+` AND c.canonical_key=?
		AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation r WHERE r.namespace_claim_id=c.id)`,
		row.NamespaceClaimID, row.Epoch, row.RelativePath, row.PositionID, canonicalKey)
	if err != nil {
		return fmt.Errorf("execute obsolete publication output cleanup: retire file claim: %w", err)
	}
	if rows != 1 || claimReused {
		return errStaleObsoleteOutputCleanup
	}
	return nil
}

func updateObsoleteOutputCleanupOperation(ctx context.Context, tx bun.Tx, operation *Operation, columns ...string) error {
	result, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column(columns...).WherePK().
		Where("operation.kind=? AND operation.attempt=? AND operation.river_job_id=? AND operation.state IN ('queued','running')",
			operation.Kind, operation.Attempt, operation.RiverJobID))
	return checkObsoleteOutputCleanupWrite(result, err)
}

func checkObsoleteOutputCleanupWrite(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errStaleObsoleteOutputCleanup
	}
	return nil
}

func failObsoleteOutputCleanupTx(
	ctx context.Context, tx bun.Tx, operation *Operation, row *ObsoletePublicationOutputCleanup,
	finished time.Time, safeError string,
) error {
	operation.State, operation.Stage = "failed", obsoleteOutputCleanupFailureStage
	operation.FinishedAt, operation.SafeError, operation.UpdatedAt = &finished, &safeError, finished
	if err := updateObsoleteOutputCleanupOperation(ctx, tx, operation, "state", "stage", "finished_at", "safe_error", "updated_at"); err != nil {
		return fmt.Errorf("execute obsolete publication output cleanup: record failure: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE obsolete_publication_output_cleanup SET state='failed',safe_error=? WHERE `+obsoleteOutputCleanupAuthorityMatch,
		append([]any{safeError}, obsoleteOutputCleanupAuthorityArgs(row)...)...)
	if err := checkObsoleteOutputCleanupWrite(result, err); err != nil {
		return fmt.Errorf("execute obsolete publication output cleanup: record failure authority: %w", err)
	}
	return nil
}

func obsoleteOutputCleanupCause(err error) (reason, safe string) {
	switch {
	case err == nil:
		return "ok", ""
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded", "Obsolete output cleanup timed out."
	case errors.Is(err, context.Canceled):
		return "cancelled", "Obsolete output cleanup was cancelled."
	case errors.Is(err, ErrRegisteredOutputPathChanged):
		return "output_path_changed", "The registered output is not in the current output directory."
	case errors.Is(err, ErrRegisteredOutputChanged):
		return "ownership_conflict", "The registered output file changed. It was not removed."
	case errors.Is(err, fs.ErrPermission):
		return "permission_denied", "The obsolete output could not be removed because access was denied."
	default:
		return "unlink_failed", obsoleteOutputCleanupFailureSafe
	}
}
