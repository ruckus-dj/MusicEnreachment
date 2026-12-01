package persistence

import (
	"context"
	"fmt"

	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// EnqueueReleaseArtwork inserts or reuses the unfinished delivery. Promoting a
// duplicate in the same transaction keeps its identity and retry schedule.
func (repository *LibraryRepository) EnqueueReleaseArtwork(ctx context.Context, client RiverInserter, args river.JobArgs, opts *river.InsertOpts) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		result, err := client.InsertTx(ctx, tx.Tx, args, opts)
		if err != nil {
			return fmt.Errorf("insert release artwork job: %w", err)
		}
		if !result.UniqueSkippedAsDuplicate || result.Job.Priority <= opts.Priority {
			return nil
		}
		// River's public update API does not expose priority. Change only that
		// field on the exact unfinished row returned by the unique insertion.
		_, err = tx.ExecContext(ctx, `UPDATE river_job SET priority=?
			WHERE id=? AND kind=? AND queue=? AND priority>?
				AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')`,
			opts.Priority, result.Job.ID, args.Kind(), opts.Queue, opts.Priority)
		if err != nil {
			return fmt.Errorf("promote release artwork job: %w", err)
		}
		return nil
	})
}
