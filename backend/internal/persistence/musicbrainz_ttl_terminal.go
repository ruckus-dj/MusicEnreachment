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

type terminalProviderRiverStamp struct {
	Present     bool
	Kind        string
	Queue       string
	State       string
	Args        string
	Attempt     int
	AttemptedAt *time.Time
	FinalizedAt *time.Time
}

type terminalProviderCandidate struct {
	Operation
	Job terminalProviderRiverStamp `bun:"embed:job_"`
}

// confirmRecovery runs after the operation CAS. A changed terminal stamp must
// roll back that write before any cooldown or dependency can be settled.
func (stamp *terminalProviderRiverStamp) confirmRecovery(ctx context.Context, tx bun.Tx, operation *Operation) error {
	if operation.RiverJobID == nil {
		return errStaleTerminalProviderDelivery
	}
	if !stamp.Present {
		// Check by ID alone: a foreign or newly live job is not a missing job.
		var present bool
		err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM river_job WHERE id=?)`, *operation.RiverJobID).Scan(ctx, &present)
		if err != nil {
			return fmt.Errorf("verify missing provider River delivery: %w", err)
		}
		if present {
			return errStaleTerminalProviderDelivery
		}
		return nil
	}

	var id int64
	err := tx.NewRaw(`UPDATE river_job
		SET metadata=jsonb_set(metadata,'{melotrove_provider_recovery_epoch}',to_jsonb(?::bigint),true)
		WHERE id=? AND kind=? AND queue=? AND state=? AND args=?::jsonb AND attempt=?
		  AND attempted_at IS NOT DISTINCT FROM ? AND finalized_at IS NOT DISTINCT FROM ?
		RETURNING id`,
		operation.ProviderExecutionEpoch, *operation.RiverJobID, stamp.Kind, stamp.Queue, stamp.State, stamp.Args,
		stamp.Attempt, stamp.AttemptedAt, stamp.FinalizedAt,
	).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return errStaleTerminalProviderDelivery
	}
	if err != nil {
		return fmt.Errorf("mark terminal provider River delivery recovered: %w", err)
	}
	return nil
}

// RecoverTerminalMusicBrainzTTL recovers active provider fetch operations
// whose captured delivery is terminal or missing. A nil jobID catches up all
// such deliveries after the listener reconnects.
func (repository *SetupManagerRepository) RecoverTerminalMusicBrainzTTL(ctx context.Context, jobID *int64) ([]uuid.UUID, error) {
	var changedIDs []uuid.UUID
	var candidates []terminalProviderCandidate
	query := repository.db.NewSelect().TableExpr("operation").
		ColumnExpr(`operation.*, j.id IS NOT NULL AS job_present,
			j.kind AS job_kind, j.queue AS job_queue, j.state AS job_state, j.args::text AS job_args,
			j.attempt AS job_attempt, j.attempted_at AS job_attempted_at, j.finalized_at AS job_finalized_at`).
		Join("LEFT JOIN river_job AS j ON j.id = operation.river_job_id").
		Where("operation.state IN ('queued', 'running')").
		Where("left(operation.kind, 9) = 'provider_'").
		Where("operation.river_job_id IS NOT NULL")
	if jobID != nil {
		query = query.Where("operation.river_job_id = ?", *jobID)
	}
	query = query.Where(`j.id IS NULL OR (j.state IN ('completed', 'cancelled', 'discarded') AND CASE
		WHEN operation.mandatory_artist_search THEN j.kind=? AND j.queue=?
			AND j.args=jsonb_build_object('operation_id',operation.id::text)
		ELSE j.kind IN ('provider_fetch_v1', 'operation_v1', ?)
			AND j.args->>'operation_id'=operation.id::text
		END)`, mandatoryArtistSearchJobKind, MusicBrainzFetchQueue, MusicBrainzTTLBackgroundJobKind)
	if err := query.Scan(ctx, &candidates); err != nil {
		return nil, fmt.Errorf("list terminal MusicBrainz TTL deliveries: %w", err)
	}
	var mandatoryErr error
	for i := range candidates {
		candidate := &candidates[i]
		operation := &candidate.Operation
		var changed bool
		var err error
		switch {
		case operation.MandatoryArtistSearch:
			changed, err = repository.recoverMandatoryArtistSearchDelivery(ctx, operation, repository.riverInserter, false, candidate.Job)
			if err != nil {
				// A mandatory wake/receipt failure must not block unrelated
				// lookup and TTL owners in the same catch-up pass.
				mandatoryErr = errors.Join(mandatoryErr, fmt.Errorf("recover terminal mandatory artist search: %w", err))
				continue
			}
		case IsRecoverableProviderTerminalOperation(operation):
			changed, err = repository.failInterruptedMusicBrainzTTL(ctx, operation,
				"The operation was interrupted. Retry the operation.", &candidate.Job)
		}
		if err != nil {
			return changedIDs, errors.Join(mandatoryErr, fmt.Errorf("recover terminal MusicBrainz TTL delivery: %w", err))
		}
		if changed {
			changedIDs = append(changedIDs, operation.ID)
		}
	}
	if jobID == nil {
		mandatoryErr = errors.Join(mandatoryErr, cleanupOrphanedMediaVersions(ctx, repository.db))
	}
	return changedIDs, mandatoryErr
}
