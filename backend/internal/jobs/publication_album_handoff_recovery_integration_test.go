//go:build integration

package jobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
)

func TestRecoverAutomaticAlbumDiscographyReplansDiscardedDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAlbumDiscographyArgs]) error {
			return nil
		}))
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error {
			return nil
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	applyID := uuid.New()
	delivery := insertAutomaticAlbumDiscographyRequest(t, ctx, db, applyID)
	args := persistence.PublicationAlbumDiscographyArgs{
		ApplyOperationID: applyID, AlbumDelivery: delivery, Owner: uuid.New(),
		ProviderSourceID: uuid.New(), ArtistMBID: uuid.NewString(), ConfigurationIdentity: uuid.NewString(),
	}
	created, err := repository.DeferAutomaticAlbumDiscography(
		ctx, applyID, args, client, &river.InsertOpts{Queue: persistence.MusicBrainzSelfHostedFetchQueue},
	)
	if err != nil || !created {
		t.Fatalf("defer automatic album = %v, %v", created, err)
	}
	recoverAndCountResumes := func(want int) {
		t.Helper()
		if err := repository.RecoverAutomaticAlbumDiscography(ctx, client); err != nil {
			t.Fatal(err)
		}
		var count int
		err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?`,
			(persistence.PublicationAutoAlbumArgs{}).Kind(), applyID.String()).Scan(ctx, &count)
		if err != nil || count != want {
			t.Fatalf("recovered album jobs = %d, %v; want %d", count, err, want)
		}
	}
	recoverAndCountResumes(0)
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now()
		WHERE kind=? AND args->>'owner'=?`, args.Kind(), args.Owner.String()); err != nil {
		t.Fatal(err)
	}
	recoverAndCountResumes(1)
	recoverAndCountResumes(1)
	var newDelivery uuid.UUID
	err = db.NewRaw(`SELECT album.album_delivery FROM publication_automatic_album album
		JOIN scan_pipeline_album pipeline USING(apply_operation_id)
		JOIN river_job job ON job.id=pipeline.job_id AND job.args->>'delivery'=album.album_delivery::text
		WHERE album.apply_operation_id=? AND album.discography_owner IS NULL AND job.state='available'`, applyID).
		Scan(ctx, &newDelivery)
	if err != nil || newDelivery == uuid.Nil || newDelivery == delivery {
		t.Fatalf("recovered delivery = %s, %v; want fresh live delivery", newDelivery, err)
	}
}
