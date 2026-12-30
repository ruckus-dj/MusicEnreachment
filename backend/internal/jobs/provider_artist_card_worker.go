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

type ProviderArtistCardWorker struct {
	river.WorkerDefaults[persistence.MusicBrainzArtistCardArgs]
	fetch *service.ProviderFetchService
}

func NewProviderArtistCardWorker(fetch *service.ProviderFetchService) *ProviderArtistCardWorker {
	return &ProviderArtistCardWorker{fetch: fetch}
}

func (*ProviderArtistCardWorker) Timeout(*river.Job[persistence.MusicBrainzArtistCardArgs]) time.Duration {
	return 2 * time.Minute
}

func (worker *ProviderArtistCardWorker) Work(ctx context.Context, job *river.Job[persistence.MusicBrainzArtistCardArgs]) error {
	if worker == nil || worker.fetch == nil || job == nil {
		return errors.New("artist card worker is not configured")
	}
	err := worker.fetch.ExecuteArtistCard(ctx, job.Args)
	if musicbrainz.DeliveryDeferred(ctx) || errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
		return musicbrainz.ErrDeliveryDeferred
	}
	if errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
		return err
	}
	if musicbrainz.TerminalRequestFailure(err) {
		return river.JobCancel(err)
	}
	return err
}
