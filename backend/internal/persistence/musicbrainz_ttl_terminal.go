package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// RecoverTerminalMusicBrainzTTL recovers active provider fetch operations
// whose captured delivery is terminal or missing. A nil jobID catches up all
// such deliveries after the listener reconnects.
func (repository *SetupManagerRepository) RecoverTerminalMusicBrainzTTL(ctx context.Context, jobID *int64) ([]uuid.UUID, error) {
	var changedIDs []uuid.UUID
	var candidates []Operation
	query := repository.db.NewSelect().Model(&candidates).
		Join("LEFT JOIN river_job AS j ON j.id = operation.river_job_id").
		Where("operation.state IN ('queued', 'running')").
		Where("left(operation.kind, 9) = 'provider_'").
		Where("operation.river_job_id IS NOT NULL")
	if jobID != nil {
		query = query.Where("operation.river_job_id = ?", *jobID)
	}
	query = query.Where(`j.id IS NULL OR (j.kind IN ('provider_fetch_v1', 'operation_v1', ?)
		AND j.state IN ('completed', 'cancelled', 'discarded')
		AND j.args->>'operation_id' = operation.id::text)`, MusicBrainzTTLBackgroundJobKind)
	if err := query.Scan(ctx); err != nil {
		return nil, fmt.Errorf("list terminal MusicBrainz TTL deliveries: %w", err)
	}
	for i := range candidates {
		if !IsRecoverableProviderTerminalOperation(&candidates[i]) {
			continue
		}
		changed, err := repository.failInterruptedMusicBrainzTTL(ctx, &candidates[i],
			"The operation was interrupted. Retry the operation.", true)
		if err != nil {
			return changedIDs, fmt.Errorf("recover terminal MusicBrainz TTL delivery: %w", err)
		}
		if changed {
			changedIDs = append(changedIDs, candidates[i].ID)
		}
	}
	return changedIDs, nil
}
