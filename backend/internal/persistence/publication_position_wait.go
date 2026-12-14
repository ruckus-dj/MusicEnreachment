package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// PublicationPositionWaitMetadata identifies the execution that snoozed on a
// live publication owner rather than another dependency.
const PublicationPositionWaitMetadata = "publication_position_wait"

const publicationPositionWaitGrant = `
	FROM publication_automatic_album_position p
	JOIN publication_automatic_album album USING (apply_operation_id, album_delivery)
	JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=album.output_epoch
	WHERE p.position_job_id=j.id AND NOT p.done
		AND j.args->>'apply_operation_id'=p.apply_operation_id::text
		AND j.args->>'delivery'=p.album_delivery::text
		AND j.args->>'position_id'=p.position_id::text
		AND album.scope @> jsonb_build_array(jsonb_build_object('position_id',p.position_id::text))
		AND j.kind=? AND j.queue=?`

// WakePublicationPositionWaits handles a committed position wake. The
// notification is only a hint; the database must prove no owner remains.
func (repository *SetupManagerRepository) WakePublicationPositionWaits(ctx context.Context, epoch, position uuid.UUID) error {
	return repository.wakePublicationPositionWaits(ctx, ` AND album.output_epoch=? AND p.position_id=?`, epoch, position)
}

// WakePublicationPositionWaitForJob handles a committed snooze event. It closes
// the race where the position release was dispatched while the job was running.
func (repository *SetupManagerRepository) WakePublicationPositionWaitForJob(ctx context.Context, jobID int64) error {
	return repository.wakePublicationPositionWaits(ctx, ` AND j.id=?`, jobID)
}

// CatchUpPublicationPositionWaits covers missed release and snooze events.
func (repository *SetupManagerRepository) CatchUpPublicationPositionWaits(ctx context.Context) error {
	return repository.wakePublicationPositionWaits(ctx, "")
}

func (repository *SetupManagerRepository) wakePublicationPositionWaits(ctx context.Context, filter string, args ...any) error {
	// River commits the marker with the snooze. Match attempted_at because
	// the next run after a snooze can reuse the same attempt number.
	_, err := repository.db.NewRaw(`UPDATE river_job j SET scheduled_at=statement_timestamp(),
		metadata=j.metadata-?::text`+
		publicationPositionWaitGrant+` AND j.state='scheduled' AND j.scheduled_at>statement_timestamp()
		AND j.metadata->>?=(extract(epoch FROM j.attempted_at)*1000000)::bigint::text
		AND NOT EXISTS (SELECT 1 FROM track_publication_attempt owner WHERE owner.position_id=p.position_id)`+filter,
		append([]any{PublicationPositionWaitMetadata, (AutomaticAlbumPositionArgs{}).Kind(),
			PublicationAutoAlbumQueue, PublicationPositionWaitMetadata}, args...)...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("wake publication position waits: %w", err)
	}
	return nil
}
