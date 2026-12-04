package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

const MatchingLocalRecheckDueJobKind = "matching_local_recheck_due_v1"

// MatchingLocalRecheckDueArgs identifies one version of a provisional obligation.
type MatchingLocalRecheckDueArgs struct {
	RecheckID uuid.UUID `json:"recheck_id"`
	DueAt     time.Time `json:"due_at"`
}

// CatchUpMatchingLocalRecheckDueJobs restores missing dispatches for existing
// provisional obligations with no delivery history. Terminal history is
// handled separately so a poison delivery is never retried on every restart.
func (repository *IncomingMatchCandidateRepository) CatchUpMatchingLocalRecheckDueJobs(ctx context.Context, limit int) (int, error) {
	if repository == nil || repository.db == nil || repository.riverInserter == nil {
		return 0, errors.New("catch up Local recheck due: repository and River client are required")
	}
	if limit < 1 || limit > 1000 {
		return 0, errors.New("catch up Local recheck due: limit must be between 1 and 1000")
	}
	type obligation struct {
		ID   uuid.UUID `bun:"id"`
		Next time.Time `bun:"next_recheck_at"`
	}
	count := 0
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var rows []obligation
		err := tx.NewRaw(`SELECT r.id,r.next_recheck_at FROM matching_local_recheck r
			WHERE r.state='waiting' AND NOT EXISTS (
				SELECT 1 FROM river_job j WHERE j.args->>'recheck_id'=r.id::text
				AND ((j.kind=? AND (j.args->>'due_at')::timestamptz=r.next_recheck_at)
					OR (j.kind IN (?,?) AND (j.args->>'due')::timestamptz=r.next_recheck_at))
			) ORDER BY r.next_recheck_at,r.id LIMIT ? FOR UPDATE OF r SKIP LOCKED`,
			MatchingLocalRecheckDueJobKind,
			MatchingLocalRecheckFetchJobKind, MatchingLocalRecheckSettlementJobKind, limit).Scan(ctx, &rows)
		if err != nil {
			return fmt.Errorf("catch up Local recheck due: select obligations: %w", err)
		}
		for _, row := range rows {
			if err := enqueueMatchingLocalRecheckDueTx(ctx, tx, repository.riverInserter, row.ID, row.Next); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (MatchingLocalRecheckDueArgs) Kind() string { return MatchingLocalRecheckDueJobKind }

func (args MatchingLocalRecheckDueArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       "matching-local-recheck",
		ScheduledAt: args.DueAt,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
			rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled,
		}},
	}
}

func enqueueMatchingLocalRecheckDueTx(ctx context.Context, tx bun.Tx, client RiverInserter, id uuid.UUID, due time.Time) error {
	if client == nil {
		return errors.New("enqueue Local recheck due: River client is required")
	}
	args := MatchingLocalRecheckDueArgs{RecheckID: id, DueAt: due.UTC()}
	opts := args.InsertOpts()
	if _, err := client.InsertTx(ctx, tx.Tx, args, &opts); err != nil {
		return fmt.Errorf("enqueue Local recheck due: %w", err)
	}
	return nil
}

// ReadExactDueMatchingLocalRecheck rejects stale or early deliveries.
func (repository *IncomingMatchCandidateRepository) ReadExactDueMatchingLocalRecheck(ctx context.Context, id uuid.UUID, due time.Time) (*MatchingLocalRecheckTarget, error) {
	target, err := repository.ReadDueMatchingLocalRecheck(ctx, id)
	if err != nil || target == nil || !target.Next.Equal(due) {
		return nil, err
	}
	return target, nil
}
