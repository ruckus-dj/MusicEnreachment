package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

// PublicationAlbumDiscographyArgs is an internal provider delivery. It is not
// an Operation: the durable publication_automatic_album row owns the handoff.
type PublicationAlbumDiscographyArgs struct {
	ApplyOperationID      uuid.UUID `json:"apply_operation_id"`
	AlbumDelivery         uuid.UUID `json:"album_delivery"`
	ArtistMBID            string    `json:"artist_mbid"`
	Owner                 uuid.UUID `json:"owner"`
	ConfigurationIdentity string    `json:"configuration_identity"`
	ProviderSourceID      uuid.UUID `json:"provider_source_id"`
	JobID                 int64     `json:"-"`
	Attempt               int       `json:"-"`
}

func (PublicationAlbumDiscographyArgs) Kind() string { return "publication_album_discography_v1" }

// DeferAutomaticAlbumDiscography hands one automatic album to the provider
// worker. The album row's nullable owner column fences the exact delivery and
// prevents a duplicate album delivery from starting another fetch.
func (repository *SetupManagerRepository) DeferAutomaticAlbumDiscography(ctx context.Context, applyID uuid.UUID, args PublicationAlbumDiscographyArgs, client RiverInserter, options *river.InsertOpts) (bool, error) {
	if repository == nil || repository.db == nil {
		return false, errors.New("automatic album discography handoff is unavailable")
	}
	if applyID == uuid.Nil || args.ApplyOperationID != applyID || args.AlbumDelivery == uuid.Nil || args.Owner == uuid.Nil || client == nil {
		return false, errors.New("automatic album discography handoff is incomplete")
	}
	created := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		result, err := tx.NewRaw(`UPDATE publication_automatic_album SET discography_owner=?
			WHERE apply_operation_id=? AND album_delivery=? AND discography_owner IS NULL AND artwork_job_id IS NULL`,
			args.Owner, applyID, args.AlbumDelivery).Exec(ctx)
		if err != nil {
			return fmt.Errorf("hand off automatic album discography: claim album: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("hand off automatic album discography: read album claim: %w", err)
		}
		if changed == 0 {
			return nil
		}
		job, err := client.InsertTx(ctx, tx.Tx, args, options)
		if err != nil {
			return fmt.Errorf("hand off automatic album discography: insert job: %w", err)
		}
		if job == nil || job.Job == nil {
			return errors.New("hand off automatic album discography: River job identity is missing")
		}
		if err := handOffAutomaticAlbumJob(ctx, tx, applyID, job.Job.ID); err != nil {
			return err
		}
		created = true
		return nil
	})
	return created, err
}

// CompleteAutomaticAlbumDiscography clears the exact provider delivery and
// inserts the next automatic album job in one transaction. A stale owner or a
// settled album is a no-op. The next job has a fresh generation, so River
// active uniqueness never points at the predecessor.
func (repository *SetupManagerRepository) CompleteAutomaticAlbumDiscography(ctx context.Context, applyID, albumDelivery, owner uuid.UUID, client RiverInserter, failure string) (bool, error) {
	return repository.completeAutomaticAlbumDiscography(ctx, applyID, albumDelivery, owner, client, failure, nil)
}

func (repository *SetupManagerRepository) CompleteAutomaticAlbumDiscographyForDelivery(ctx context.Context, args PublicationAlbumDiscographyArgs, client RiverInserter, failure string) (bool, error) {
	return repository.completeAutomaticAlbumDiscography(ctx, args.ApplyOperationID, args.AlbumDelivery, args.Owner, client, failure, &args)
}

func (repository *SetupManagerRepository) completeAutomaticAlbumDiscography(ctx context.Context, applyID, albumDelivery, owner uuid.UUID, client RiverInserter, failure string, delivery *PublicationAlbumDiscographyArgs) (bool, error) {
	if repository == nil || repository.db == nil {
		return false, errors.New("automatic album discography resume is unavailable")
	}
	if applyID == uuid.Nil || albumDelivery == uuid.Nil || owner == uuid.Nil || client == nil {
		return false, errors.New("automatic album discography resume is incomplete")
	}
	resumed := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if delivery != nil {
			fence := ArtistDiscographyOwner{Album: &ArtistDiscographyAlbumOwner{
				ApplyOperationID: applyID, AlbumDelivery: albumDelivery, Owner: owner, JobID: delivery.JobID, Attempt: delivery.Attempt,
			}}
			if err := lockArtistDiscographyOwner(ctx, tx, fence, delivery.ProviderSourceID, delivery.ConfigurationIdentity, delivery.ArtistMBID); err != nil {
				if errors.Is(err, ErrArtistDiscographyOwnerStale) {
					return nil
				}
				return err
			}
		}
		nextDelivery := uuid.New()
		result, err := tx.NewRaw(`UPDATE publication_automatic_album
			SET discography_owner=NULL,album_delivery=?
			WHERE apply_operation_id=? AND album_delivery=? AND discography_owner=? AND artwork_job_id IS NULL`,
			nextDelivery, applyID, albumDelivery, owner).Exec(ctx)
		if err != nil {
			return fmt.Errorf("resume automatic album after discography: clear owner: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("resume automatic album after discography: read owner change: %w", err)
		}
		if changed == 0 {
			return nil
		}
		args := PublicationAutoAlbumArgs{ApplyOperationID: applyID, Delivery: nextDelivery, DiscographyFailure: failure}
		job, err := client.InsertTx(ctx, tx.Tx, args, automaticAlbumResumeInsertOpts())
		if err != nil {
			return fmt.Errorf("resume automatic album after discography: insert job: %w", err)
		}
		if job == nil || job.Job == nil {
			return errors.New("resume automatic album after discography: River job identity is missing")
		}
		if err := handOffAutomaticAlbumJob(ctx, tx, applyID, job.Job.ID); err != nil {
			return err
		}
		resumed = true
		return nil
	})
	return resumed, err
}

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
