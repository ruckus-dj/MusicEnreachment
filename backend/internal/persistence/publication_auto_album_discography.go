package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

func handOffAutomaticAlbumJob(ctx context.Context, tx bun.IDB, applyID uuid.UUID, jobID int64) error {
	if _, err := tx.NewRaw(`UPDATE scan_pipeline_album SET job_id=?
		WHERE apply_operation_id=? AND completed_at IS NULL`, jobID, applyID).Exec(ctx); err != nil {
		return fmt.Errorf("hand off automatic album publication job: %w", err)
	}
	return nil
}

func automaticAlbumResumeInsertOpts() *river.InsertOpts {
	return &river.InsertOpts{
		Queue: PublicationAutoAlbumQueue,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			},
		},
	}
}
