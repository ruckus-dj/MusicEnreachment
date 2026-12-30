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

type catalogEntityExecutor interface {
	ExecuteCatalogEntity(context.Context, persistence.MusicBrainzCatalogEntityArgs) error
}

type ProviderCatalogEntityWorker struct {
	river.WorkerDefaults[persistence.MusicBrainzCatalogEntityArgs]
	fetch catalogEntityExecutor
}

func NewProviderCatalogEntityWorker(fetch catalogEntityExecutor) *ProviderCatalogEntityWorker {
	return &ProviderCatalogEntityWorker{fetch: fetch}
}

func (*ProviderCatalogEntityWorker) Timeout(*river.Job[persistence.MusicBrainzCatalogEntityArgs]) time.Duration {
	return 2 * time.Minute
}

func (worker *ProviderCatalogEntityWorker) Work(ctx context.Context, job *river.Job[persistence.MusicBrainzCatalogEntityArgs]) error {
	if worker == nil || worker.fetch == nil || job == nil {
		return errors.New("catalog entity worker is not configured")
	}
	if job.Args.Manual && len(job.Args.RecordingIDs) != 0 && job.JobRow != nil {
		bounded, cancel := context.WithDeadline(ctx, persistence.ManualRecordingDeadline(job.CreatedAt))
		defer cancel()
		if bounded.Err() != nil {
			return river.JobCancel(bounded.Err())
		}
		ctx = musicbrainz.WithRequestLimits(bounded, 3, persistence.ManualRecordingDeadline(job.CreatedAt), time.Time{})
	}
	err := worker.fetch.ExecuteCatalogEntity(ctx, job.Args)
	if musicbrainz.DeliveryDeferred(ctx) || errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
		return musicbrainz.ErrDeliveryDeferred
	}
	if errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
		return err
	}
	if len(job.Args.RecordingIDs) > 0 && errors.Is(err, persistence.ErrCatalogDisabled) {
		return snoozeDelivery(time.Second, err)
	}
	if errors.Is(err, service.ErrCatalogEntityInvalid) || errors.Is(err, service.ErrCatalogEntityStale) ||
		musicbrainz.TerminalRequestFailure(err) || errors.Is(err, musicbrainz.ErrDeliveryDeadline) {
		return river.JobCancel(err)
	}
	return err
}
