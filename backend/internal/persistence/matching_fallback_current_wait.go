package persistence

import (
	"context"

	"github.com/google/uuid"
)

// Get exposes the current published evaluation snapshot to matching workers.
func (repository *SetupManagerRepository) Get(ctx context.Context, groupID uuid.UUID) (*IncomingMatchEvaluationHeader, []IncomingMatchCandidate, error) {
	return NewIncomingMatchCandidateRepository(repository.db).Get(ctx, groupID)
}
