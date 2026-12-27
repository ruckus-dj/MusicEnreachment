package jobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type PublishedSearchWorker struct {
	river.WorkerDefaults[persistence.PublishedSearchArgs]
	Fetch *service.ProviderFetchService
	Local *service.MatchingLocalCatalogSnapshotService
}

func (*PublishedSearchWorker) Timeout(*river.Job[persistence.PublishedSearchArgs]) time.Duration {
	return 15 * time.Minute
}

func (worker *PublishedSearchWorker) Work(ctx context.Context, job *river.Job[persistence.PublishedSearchArgs]) error {
	return worker.Fetch.SearchPublishedAlbum(ctx, job.Args, worker.Local)
}
