package persistence

import (
	"context"
	"fmt"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

// LibraryReleaseCoversQueue is the independent pool for exact-edition cover
// downloads. Publication and discovery share this queue.
const LibraryReleaseCoversQueue = "library-release-covers"

// LibraryEditionArtworkArgs names the exact provider edition. Artist, local
// release and publication identities are deliberately not part of the job key.
type LibraryEditionArtworkArgs struct {
	ReleaseMBID string `json:"release_mbid"`
	FrontOnly   bool   `json:"front_only,omitempty"` // Cache provider evidence without selecting or applying it.
}

func (LibraryEditionArtworkArgs) Kind() string { return "library_edition_artwork_v1" }

// ReleaseArtworkInsertOpts is the one cover-job admission policy. Active work
// for the same exact MBID is reused so a publication request can only raise its
// priority and never replace its identity or retry schedule.
func ReleaseArtworkInsertOpts(priority int) *river.InsertOpts {
	return &river.InsertOpts{
		Queue: LibraryReleaseCoversQueue, MaxAttempts: 5, Priority: priority,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRetryable,
				rivertype.JobStateRunning,
				rivertype.JobStateScheduled,
			},
		},
	}
}

// EnqueueReleaseArtwork inserts or reuses the unfinished delivery. Promoting a
// duplicate in the same transaction keeps its identity and retry schedule.
func (repository *LibraryRepository) EnqueueReleaseArtwork(ctx context.Context, client RiverInserter, args river.JobArgs, opts *river.InsertOpts) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := insertReleaseArtworkJobTx(ctx, tx, client, args, opts)
		return err
	})
}

// insertReleaseArtworkJobTx is shared by the background sweep and the automatic
// album handoff so both paths reuse and promote the same unfinished job.
func insertReleaseArtworkJobTx(ctx context.Context, tx bun.Tx, client RiverInserter, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	result, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return nil, fmt.Errorf("insert release artwork job: %w", err)
	}
	if result == nil || result.Job == nil {
		return nil, fmt.Errorf("insert release artwork job: River job identity is missing")
	}
	if err := rememberLibraryArtworkDelivery(ctx, tx, args, opts.Priority, result); err != nil {
		return nil, err
	}
	if !result.UniqueSkippedAsDuplicate || result.Job.Priority <= opts.Priority {
		return result, nil
	}
	// River's public update API does not expose priority. Change only that
	// field on the exact unfinished row returned by the unique insertion.
	if _, err = tx.ExecContext(ctx, `UPDATE river_job SET priority=?
		WHERE id=? AND kind=? AND queue=? AND priority>?
			AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')`,
		opts.Priority, result.Job.ID, args.Kind(), opts.Queue, opts.Priority); err != nil {
		return nil, fmt.Errorf("promote release artwork job: %w", err)
	}
	return result, nil
}
