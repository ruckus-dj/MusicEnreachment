package persistence

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// WakePublicationStagingWaiter accelerates one existing snooze. The hint is
// not a reservation: the worker must still remeasure under .quota. A lost
// wake (including a release before River commits the snooze) costs at most
// the normal fallback delay, never a new job or a lost publication.
func (repository *SetupManagerRepository) WakePublicationStagingWaiter(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	result, err := repository.db.ExecContext(ctx, `WITH waiting AS (
		SELECT j.id,j.attempted_at,j.scheduled_at,j.xmin AS version FROM river_job j
		JOIN operation o ON o.river_job_id=j.id AND o.id::text=j.args->>'operation_id'
		JOIN track_publication_attempt a ON a.operation_id=o.id
		WHERE j.kind=? AND j.queue=? AND j.state='scheduled' AND j.scheduled_at>now()
		  AND j.metadata->>'staging_capacity_us' = (extract(epoch FROM j.attempted_at)*1000000)::bigint::text
		  AND a.prepared_candidate IS NULL
		ORDER BY j.attempted_at,j.id LIMIT 1
	)
	UPDATE river_job j SET scheduled_at=now(),metadata=j.metadata-'staging_capacity_us'
	FROM waiting w WHERE j.id=w.id AND j.state='scheduled' AND j.attempted_at=w.attempted_at
	  AND j.scheduled_at=w.scheduled_at AND j.xmin=w.version`,
		publication.TrackArgs{}.Kind(), publication.PreparationQueue)
	if err == nil {
		var count int64
		count, err = result.RowsAffected()
		if err == nil && count > 1 {
			err = errors.New("multiple staging waiters updated")
		}
	}
	if err != nil {
		slog.WarnContext(ctx, "cannot accelerate publication staging wait; scheduled retry retained")
	}
}
