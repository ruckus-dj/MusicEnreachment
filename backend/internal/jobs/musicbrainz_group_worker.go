package jobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type MusicBrainzGroupWorker struct {
	river.WorkerDefaults[persistence.MusicBrainzGroupArgs]
	Fetch *service.ProviderFetchService
}

func (*MusicBrainzGroupWorker) Timeout(*river.Job[persistence.MusicBrainzGroupArgs]) time.Duration {
	return -1
}

func (worker *MusicBrainzGroupWorker) Work(ctx context.Context, job *river.Job[persistence.MusicBrainzGroupArgs]) error {
	return worker.Fetch.RefreshMusicBrainzGroup(ctx, job.Args)
}
