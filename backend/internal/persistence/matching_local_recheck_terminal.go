package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// RecoverMatchingLocalRecheckForTerminalJob wakes one waiting due version.
// Neither the job's final state nor its argument history determines the inputs
// of the next attempt.
func (repository *IncomingMatchCandidateRepository) RecoverMatchingLocalRecheckForTerminalJob(ctx context.Context, jobID int64) (bool, error) {
	if repository == nil || repository.db == nil || repository.riverInserter == nil || jobID < 1 {
		return false, errors.New("recover Local recheck terminal: repository, River client and job ID are required")
	}
	var claim struct {
		ID  uuid.UUID `bun:"recheck_id"`
		Due time.Time `bun:"due"`
	}
	err := repository.db.NewRaw(`SELECT (args->>'recheck_id')::uuid AS recheck_id,
		COALESCE(args->>'due_at',args->>'due')::timestamptz AS due FROM river_job
		WHERE id=? AND kind IN (?,?,?) AND state IN ('completed','cancelled','discarded')
		 AND args->>'recheck_id' IS NOT NULL AND COALESCE(args->>'due_at',args->>'due') IS NOT NULL`,
		jobID, MatchingLocalRecheckDueJobKind, MatchingLocalRecheckFetchJobKind, MatchingLocalRecheckSettlementJobKind).Scan(ctx, &claim)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (claim.ID == uuid.Nil || claim.Due.IsZero()) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("recover Local recheck terminal: read claim: %w", err)
	}
	count, err := repository.recoverMatchingLocalRecheckDueJobs(ctx, 1, claim.ID, claim.Due)
	return count == 1, err
}
