package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

const mandatoryArtistSearchJobKind = "provider_fetch_v1"

type mandatoryArtistSearchRecoveryArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (mandatoryArtistSearchRecoveryArgs) Kind() string { return mandatoryArtistSearchJobKind }

// RecoverMandatoryMatchingProviderDeliveries runs before workers at startup.
// Only a genuinely missing River row can be replaced without a new application
// attempt. A present terminal row is left to the ordinary terminal listener.
func (repository *SetupManagerRepository) RecoverMandatoryMatchingProviderDeliveries(ctx context.Context, client RiverInserter) error {
	var candidates []Operation
	if err := repository.db.NewSelect().Model(&candidates).ColumnExpr("operation.*").
		Join("LEFT JOIN river_job AS j ON j.id=operation.river_job_id").
		Where("operation.mandatory_artist_search AND operation.state IN ('queued','running')").
		Where("operation.river_job_id > 0 AND j.id IS NULL").
		OrderExpr("operation.id").Scan(ctx); err != nil {
		return fmt.Errorf("list missing mandatory artist search deliveries: %w", err)
	}
	var recoveryErr error
	for i := range candidates {
		if _, err := repository.recoverMandatoryArtistSearchDelivery(ctx, &candidates[i], client, true, terminalProviderRiverStamp{}); err != nil {
			recoveryErr = errors.Join(recoveryErr, err)
		}
	}
	return recoveryErr
}

func (repository *SetupManagerRepository) recoverMandatoryArtistSearchDelivery(
	ctx context.Context, expected *Operation, client RiverInserter, startup bool, job terminalProviderRiverStamp,
) (bool, error) {
	if expected.RiverJobID == nil || *expected.RiverJobID < 1 || expected.Attempt < 1 {
		return false, nil
	}
	settled := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Share the worker and explicit retry observation. Stale scope cannot
		// authorize a send or replay, but an exact terminal delivery still
		// needs to release its dependency.
		scope, err := observeMandatoryArtistSearchCapture(ctx, tx, expected.ID)
		if err != nil && !errors.Is(err, ErrMandatoryArtistSearchStale) {
			return err
		}
		var operation *Operation
		if scope != nil {
			operation = scope.Operation
		} else {
			operation = new(Operation)
			if err := tx.NewRaw(`SELECT operation.* FROM operation WHERE id=?`, expected.ID).Scan(ctx, operation); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("read mandatory artist search recovery operation: %w", err)
			}
		}
		if !operation.MandatoryArtistSearch || operation.Kind != "provider_artist_search" ||
			(operation.State != "queued" && operation.State != "running") ||
			operation.Attempt != expected.Attempt || operation.ProviderExecutionEpoch != expected.ProviderExecutionEpoch ||
			operation.RiverJobID == nil || *operation.RiverJobID != *expected.RiverJobID {
			return nil
		}
		if scope != nil && scope.parentActive() && !scope.Outcome.Valid {
			settled, err = settleAcceptedMandatoryArtistSearch(ctx, tx, scope, client, "provider_result_reused")
			if err != nil {
				return err
			}
			if settled {
				return job.confirmRecovery(ctx, tx, operation)
			}
			if startup && operation.MandatoryArtistSearchAttempts < MandatoryArtistSearchMaxAttempts {
				if err := replaceMissingMandatoryArtistSearchDelivery(ctx, tx, client, scope.RunID, operation); err != nil {
					return err
				}
				if err := scope.confirm(ctx, tx); err != nil {
					return err
				}
				return job.confirmRecovery(ctx, tx, operation)
			}
		}

		// A terminal River row or a lost delivery does not prove a provider
		// outage, even with no sends left in the saved budget.
		now := time.Now().UTC()
		observed := *operation
		safe := "The operation was interrupted. Retry the operation."
		operation.State, operation.Stage, operation.SafeError = "failed", "provider_fetch_failed", &safe
		operation.FinishedAt, operation.UpdatedAt = &now, now
		operation.ProviderDeliveryClaimedAt = nil
		operation.ProviderExecutionEpoch++
		result, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).
			Column("state", "stage", "safe_error", "finished_at", "updated_at", "provider_delivery_claimed_at", "provider_execution_epoch").
			Where(mandatoryArtistSearchCAS, mandatoryArtistSearchCASArgs(&observed)...))
		if err != nil {
			return fmt.Errorf("settle mandatory artist search delivery: %w", err)
		}
		if err := requireRowsAffected(result, 1, "settle mandatory artist search delivery"); err != nil {
			return err
		}
		if err := job.confirmRecovery(ctx, tx, operation); err != nil {
			return err
		}
		if err := settleMandatoryArtistSearchDependency(ctx, tx, client, operation, scope); err != nil {
			return err
		}
		settled = true
		return nil
	})
	if errors.Is(err, errStaleTerminalProviderDelivery) {
		return false, nil
	}
	return settled && err == nil, err
}

func replaceMissingMandatoryArtistSearchDelivery(ctx context.Context, tx bun.Tx, client RiverInserter, runID uuid.UUID, operation *Operation) error {
	if client == nil {
		return errors.New("replace missing mandatory artist search delivery: River client is required")
	}
	opts := &river.InsertOpts{Queue: MusicBrainzFetchQueue}
	if operation.MandatoryArtistSearchRetryAt != nil {
		opts.ScheduledAt = *operation.MandatoryArtistSearchRetryAt
	}
	opts, err := scheduledMusicBrainzOpts(ctx, tx, runID, opts)
	if err != nil {
		return err
	}
	inserted, err := client.InsertTx(ctx, tx.Tx, mandatoryArtistSearchRecoveryArgs{OperationID: operation.ID}, opts)
	if err != nil {
		return fmt.Errorf("replace missing mandatory artist search delivery: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID < 1 || inserted.Job.ID == *operation.RiverJobID {
		return errors.New("replace missing mandatory artist search delivery: invalid replacement River identity")
	}
	result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET river_job_id=?,provider_delivery_claimed_at=NULL,
		provider_execution_epoch=provider_execution_epoch+1,updated_at=clock_timestamp()`+mandatoryArtistSearchCASWhere),
		append([]any{inserted.Job.ID}, mandatoryArtistSearchCASArgs(operation)...)...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("record replacement mandatory artist search delivery: %w", err)
	}
	return requireRowsAffected(result, 1, "replace mandatory artist search delivery")
}
