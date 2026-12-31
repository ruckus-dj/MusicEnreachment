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

type PublishedSearchWorker struct {
	river.WorkerDefaults[persistence.PublishedSearchArgs]
	Published service.PublishedSearch
}

func (*PublishedSearchWorker) Timeout(*river.Job[persistence.PublishedSearchArgs]) time.Duration {
	return 15 * time.Minute
}

func (worker *PublishedSearchWorker) Work(ctx context.Context, job *river.Job[persistence.PublishedSearchArgs]) error {
	if job.Args.Code == "musicbrainz" && !musicbrainz.HasDelivery(ctx) {
		return persistence.ErrMusicBrainzDeliveryJournal
	}
	err := worker.Published.SearchPublishedAlbum(ctx, job.Args)
	if errors.Is(err, persistence.ErrEditionScoreBlocked) {
		return river.JobCancel(err)
	}
	if job.Args.Code == "musicbrainz" {
		return artistCatalogDeliveryError(ctx, err)
	}
	return err
}
