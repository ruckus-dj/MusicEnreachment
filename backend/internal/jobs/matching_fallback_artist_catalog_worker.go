package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type FallbackArtistCatalogWorker struct {
	river.WorkerDefaults[persistence.FallbackArtistCatalogArgs]
	Acquisition *service.MatchingAcquisitionService
}

func (*FallbackArtistCatalogWorker) Timeout(*river.Job[persistence.FallbackArtistCatalogArgs]) time.Duration {
	return 30 * time.Minute
}

func (worker *FallbackArtistCatalogWorker) Work(ctx context.Context, job *river.Job[persistence.FallbackArtistCatalogArgs]) error {
	if worker.Acquisition == nil || job == nil || job.JobRow == nil || job.AttemptedAt == nil || job.Queue != persistence.MusicBrainzFetchQueue {
		return errors.New("invalid artist catalog delivery")
	}
	err := worker.Acquisition.FetchFallbackArtistCatalog(ctx, persistence.FallbackArtistDelivery{
		FallbackArtistCatalogArgs: job.Args, JobID: job.ID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt,
	})
	return artistCatalogDeliveryError(ctx, err)
}

func artistCatalogDeliveryError(ctx context.Context, err error) error {
	if musicbrainz.DeliveryDeferred(ctx) || errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
		return musicbrainz.ErrDeliveryDeferred
	}
	if errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
		return err
	}
	if musicbrainz.TerminalRequestFailure(err) || errors.Is(err, musicbrainz.ErrDeliveryDeadline) ||
		errors.Is(err, service.ErrInvalidArtistDiscographyEvidence) {
		return river.JobCancel(err)
	}
	return err
}
