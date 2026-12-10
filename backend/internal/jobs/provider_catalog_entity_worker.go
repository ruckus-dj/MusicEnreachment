package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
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
	err := worker.fetch.ExecuteCatalogEntity(ctx, job.Args)
	if errors.Is(err, service.ErrCatalogEntityInvalid) || errors.Is(err, service.ErrCatalogEntityStale) {
		return river.JobCancel(err)
	}
	return err
}
