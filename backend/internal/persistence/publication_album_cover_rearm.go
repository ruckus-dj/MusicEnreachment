package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// RearmAutomaticAlbumCover consumes the current readiness generation if its
// cover answer expired before position admission. It registers the next exact
// cover predecessor and lets its commit create fresh position readiness
// deliveries. Lyrics inputs and receipts remain unchanged.
func (repository *SetupManagerRepository) RearmAutomaticAlbumCover(ctx context.Context, args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution, edition uuid.UUID, client RiverInserter) error {
	if edition == uuid.Nil || client == nil {
		return ErrPublicationAdmissionConflict
	}
	mbid := edition.String()
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockAutomaticAlbumArtwork(ctx, tx, mbid); err != nil {
			return err
		}
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil || row == nil {
			return err
		}
		position, err := lockAutomaticAlbumReadyPosition(ctx, tx, args, execution)
		if err != nil || position == nil {
			return err
		}
		current, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, row.ReleaseID, false)
		if errors.Is(err, ErrLibraryReleaseNotFound) || err == nil && (!linked || current != mbid) {
			return ErrPublicationAlbumEditionChanged
		}
		if err != nil {
			return err
		}
		ready, err := automaticAlbumArtworkReady(ctx, tx, mbid)
		if err != nil {
			return err
		}
		if ready {
			// A front answer won the race. Retry this same delivery with it.
			return ErrPublicationAlbumArtworkChanged
		}
		job, err := insertReleaseArtworkJobTx(ctx, tx, client, LibraryEditionArtworkArgs{ReleaseMBID: mbid}, ReleaseArtworkInsertOpts(automaticAlbumArtworkPriority))
		if err != nil {
			return err
		}
		for i := range scope {
			if prerequisite := scope[i].Prerequisites; prerequisite != nil && !prerequisite.Done {
				prerequisite.CoverReady = false
				prerequisite.PositionJobID = 0
			}
		}
		if err := saveAutomaticAlbumPrerequisites(ctx, tx, row, scope); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`UPDATE publication_automatic_album SET artwork_job_id=? WHERE apply_operation_id=? AND album_delivery=?`,
			job.Job.ID, row.ApplyOperationID, row.Delivery).Exec(ctx); err != nil {
			return fmt.Errorf("attach renewed automatic album artwork: %w", err)
		}
		return handOffAutomaticAlbumJob(ctx, tx, row.ApplyOperationID, job.Job.ID)
	})
}
