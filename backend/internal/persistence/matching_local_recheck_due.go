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

// CatchUpMatchingLocalRecheckDueJobs restores waiting obligations without
// active deliveries. Terminal history determines backoff, not authority to
// suppress new work permanently.
func (repository *IncomingMatchCandidateRepository) CatchUpMatchingLocalRecheckDueJobs(ctx context.Context, limit int) (int, error) {
	return repository.recoverMatchingLocalRecheckDueJobs(ctx, limit, uuid.Nil, time.Time{})
}

func (repository *IncomingMatchCandidateRepository) recoverMatchingLocalRecheckDueJobs(
	ctx context.Context, limit int, exactID uuid.UUID, exactDue time.Time,
) (int, error) {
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
			WHERE r.state='waiting' AND (? OR (r.id=? AND r.next_recheck_at=?))
			AND NOT EXISTS (
				SELECT 1 FROM river_job j WHERE j.state IN (?) AND j.kind IN (?,?,?)
				  AND `+matchingLocalRecheckExactClaimSQL+` AND `+matchingLocalRecheckOwnsDeliverySQL+`
			) ORDER BY r.next_recheck_at,r.id LIMIT ? FOR UPDATE OF r SKIP LOCKED`,
			exactID == uuid.Nil, exactID, exactDue, bun.List(matchingLocalRecheckActiveJobStates),
			MatchingLocalRecheckDueJobKind,
			MatchingLocalRecheckFetchJobKind, MatchingLocalRecheckSettlementJobKind, limit).Scan(ctx, &rows)
		if err != nil {
			return fmt.Errorf("catch up Local recheck due: select obligations: %w", err)
		}
		for _, row := range rows {
			// Recheck after gaining the row lock: a concurrent stage may have
			// delivered its successor after the candidate query's snapshot.
			var last struct {
				State       string       `bun:"state"`
				FinalizedAt sql.NullTime `bun:"finalized_at"`
			}
			err := tx.NewRaw(`SELECT j.state,j.finalized_at FROM matching_local_recheck r
				JOIN river_job j ON `+matchingLocalRecheckExactClaimSQL+`
				WHERE r.id=? AND j.kind IN (?,?,?)
				  AND (j.state NOT IN (?) OR `+matchingLocalRecheckOwnsDeliverySQL+`)
				ORDER BY (j.state IN (?)) DESC, j.id DESC LIMIT 1`,
				row.ID, MatchingLocalRecheckDueJobKind, MatchingLocalRecheckFetchJobKind, MatchingLocalRecheckSettlementJobKind,
				bun.List(matchingLocalRecheckActiveJobStates), bun.List(matchingLocalRecheckActiveJobStates)).Scan(ctx, &last)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			schedule := row.Next
			if err == nil {
				switch last.State {
				case "completed":
					// Most successful jobs deliver a successor. Bound the retry
					// rate if a successful no-op leaves the obligation waiting.
					schedule = last.FinalizedAt.Time.Add(time.Minute)
				case "cancelled", "discarded":
					schedule = last.FinalizedAt.Time.Add(15 * time.Minute)
				default:
					continue // An active job now owns delivery.
				}
				if schedule.Before(row.Next) {
					schedule = row.Next
				}
			}
			if err := enqueueMatchingLocalRecheckDueAtTx(ctx, tx, repository.riverInserter, row.ID, row.Next, schedule); err != nil {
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
		Queue:       MatchingLocalRecheckQueue,
		ScheduledAt: args.DueAt,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
			rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled,
		}},
	}
}

func enqueueMatchingLocalRecheckDueTx(ctx context.Context, tx bun.Tx, client RiverInserter, id uuid.UUID, due time.Time) error {
	return enqueueMatchingLocalRecheckDueAtTx(ctx, tx, client, id, due, due)
}

func enqueueMatchingLocalRecheckDueAtTx(ctx context.Context, tx bun.Tx, client RiverInserter, id uuid.UUID, due, schedule time.Time) error {
	if client == nil {
		return errors.New("enqueue Local recheck due: River client is required")
	}
	args := MatchingLocalRecheckDueArgs{RecheckID: id, DueAt: due.UTC()}
	opts := args.InsertOpts()
	opts.ScheduledAt = schedule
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
