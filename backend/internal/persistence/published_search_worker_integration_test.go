//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// The external package can run the worker without an import cycle. The
// fixture controls the candidate page and the point between score and ACK.
func TestPublishedSearchPinnedAlbumPostgreSQL(t *testing.T) {
	persistence.CheckPublishedSearchPinnedAlbumPostgreSQL(t, func(ctx context.Context, cache *persistence.ProviderCacheRepository,
		args persistence.PublishedSearchArgs, now time.Time, evaluate func(context.Context, persistence.PublishedAlbum) (persistence.PublishedSearchResult, error),
	) error {
		worker := jobs.PublishedSearchWorker{Published: service.PublishedSearch{
			Cache: cache,
			Now:   func() time.Time { return now },
			EvaluatePublishedCatalog: func(ctx context.Context, _ persistence.PublishedSearchArgs, album persistence.PublishedAlbum) (persistence.PublishedSearchResult, error) {
				return evaluate(ctx, album)
			},
		}}
		job := &river.Job[persistence.PublishedSearchArgs]{Args: args}
		ctx, stop := context.WithTimeout(ctx, worker.Timeout(job))
		defer stop()
		err := worker.Work(ctx, job)
		var cancel *river.JobCancelError
		if errors.As(err, &cancel) {
			return errors.New("published search cancelled instead of retrying")
		}
		return err
	})
}
