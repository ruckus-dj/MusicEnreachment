package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// RecoverTerminalMusicBrainzTTL recovers active provider fetch operations
// whose captured delivery is terminal or missing. A nil jobID catches up all
// such deliveries after the listener reconnects.
func (repository *SetupManagerRepository) RecoverTerminalMusicBrainzTTL(ctx context.Context, jobID *int64) ([]uuid.UUID, error) {
	var changedIDs []uuid.UUID
	var candidates []Operation
	query := repository.db.NewSelect().Model(&candidates).ColumnExpr("operation.*").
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
	if err := query.Scan(ctx); err != nil {
		return nil, fmt.Errorf("list terminal MusicBrainz TTL deliveries: %w", err)
	}
	var mandatoryErr error
	for i := range candidates {
		operation := &candidates[i]
		var changed bool
		var err error
		switch {
		case operation.MandatoryArtistSearch:
			changed, err = repository.recoverMandatoryArtistSearchDelivery(ctx, operation, repository.riverInserter, false)
			if err != nil {
				// A mandatory wake/receipt failure must not block unrelated
				// lookup and TTL owners in the same catch-up pass.
				mandatoryErr = errors.Join(mandatoryErr, fmt.Errorf("recover terminal mandatory artist search: %w", err))
				continue
			}
		case IsRecoverableProviderTerminalOperation(operation):
			changed, err = repository.failInterruptedMusicBrainzTTL(ctx, operation,
				"The operation was interrupted. Retry the operation.", true)
		}
		if err != nil {
			return changedIDs, errors.Join(mandatoryErr, fmt.Errorf("recover terminal MusicBrainz TTL delivery: %w", err))
		}
		if changed {
			changedIDs = append(changedIDs, operation.ID)
		}
	}
	return changedIDs, mandatoryErr
}
