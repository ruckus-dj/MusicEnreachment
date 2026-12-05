package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// RecoverTerminalMusicBrainzTTL recovers active TTL and direct lookup operations whose
// captured delivery is terminal. A nil jobID also catches up deliveries whose
// River row was pruned while the listener was disconnected.
func (repository *SetupManagerRepository) RecoverTerminalMusicBrainzTTL(ctx context.Context, jobID *int64) ([]uuid.UUID, error) {
	var changedIDs []uuid.UUID
	var candidates []Operation
	query := repository.db.NewSelect().Model(&candidates).
		Join("LEFT JOIN river_job AS j ON j.id = operation.river_job_id").
		Where("operation.state IN ('queued', 'running')").
		Where("operation.river_job_id IS NOT NULL")
	if jobID != nil {
		query = query.Where("j.id = ?", *jobID)
	}
	query = query.Where(`j.id IS NULL OR (j.kind IN ('provider_fetch_v1', 'operation_v1', ?)
		AND j.state IN ('completed', 'cancelled', 'discarded')
		AND j.args->>'operation_id' = operation.id::text)`, MusicBrainzTTLBackgroundJobKind)
	if err := query.Scan(ctx); err != nil {
		return nil, fmt.Errorf("list terminal MusicBrainz TTL deliveries: %w", err)
	}
	for i := range candidates {
		if !IsRecoverableMusicBrainzTerminalOperation(&candidates[i]) {
			continue
		}
		changed, err := repository.failInterruptedMusicBrainzTTL(ctx, &candidates[i],
			"The operation was interrupted. Retry the operation.", true, jobID == nil)
		if err != nil {
			return changedIDs, fmt.Errorf("recover terminal MusicBrainz TTL delivery: %w", err)
		}
		if changed {
			changedIDs = append(changedIDs, candidates[i].ID)
		}
	}
	return changedIDs, nil
}
