package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// RecoverAutomaticAlbumDiscography replans requests whose provider delivery
// could not finish its handoff. A queued, running, or retrying job keeps its
// owner. If a normal resume won the race, the exact owner check is a no-op.
func (repository *SetupManagerRepository) RecoverAutomaticAlbumDiscography(ctx context.Context, client RiverInserter) error {
	var candidates []struct {
		ApplyID  uuid.UUID `bun:"apply_operation_id"`
		Delivery uuid.UUID `bun:"album_delivery"`
		Owner    uuid.UUID `bun:"discography_owner"`
	}
	err := repository.db.NewRaw(`SELECT album.apply_operation_id,album.album_delivery,album.discography_owner
		FROM publication_automatic_album album
		WHERE album.discography_owner IS NOT NULL AND album.artwork_job_id IS NULL AND NOT EXISTS (
			SELECT 1 FROM river_job job WHERE job.kind=?
			AND job.args->>'apply_operation_id'=album.apply_operation_id::text
			AND job.args->>'album_delivery'=album.album_delivery::text
			AND job.args->>'owner'=album.discography_owner::text
			AND job.state IN ('available','pending','running','retryable','scheduled')
		)
		ORDER BY album.apply_operation_id LIMIT 32`, (PublicationAlbumDiscographyArgs{}).Kind()).Scan(ctx, &candidates)
	if err != nil {
		return fmt.Errorf("read orphaned automatic album discography deliveries: %w", err)
	}
	var problems []error
	for _, candidate := range candidates {
		_, err := repository.CompleteAutomaticAlbumDiscography(
			ctx, candidate.ApplyID, candidate.Delivery, candidate.Owner, client, "",
		)
		if err != nil {
			problems = append(problems, fmt.Errorf("recover automatic album discography %s: %w", candidate.ApplyID, err))
		}
	}
	return errors.Join(problems...)
}
