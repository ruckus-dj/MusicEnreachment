package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// publicationAlbumDiscographyFetcher is the album-owned provider boundary. It
// keeps the internal discography delivery out of the user-facing operation
// ledger.
type publicationAlbumDiscographyFetcher interface {
	EnsureArtistDiscographyForDelivery(context.Context, persistence.PublicationAlbumDiscographyArgs) (bool, error)
	CompleteArtistDiscographyHandoff(context.Context, persistence.PublicationAlbumDiscographyArgs) (bool, error)
	FailArtistDiscographyHandoff(context.Context, persistence.PublicationAlbumDiscographyArgs, string) (bool, error)
}

// PublicationAlbumDiscographyWorker fetches an artist's complete MusicBrainz
// discography for one durable automatic album request, then resumes the album.
type PublicationAlbumDiscographyWorker struct {
	river.WorkerDefaults[persistence.PublicationAlbumDiscographyArgs]
	fetch publicationAlbumDiscographyFetcher
}

func NewPublicationAlbumDiscographyWorker(fetch publicationAlbumDiscographyFetcher) *PublicationAlbumDiscographyWorker {
	return &PublicationAlbumDiscographyWorker{fetch: fetch}
}

func (*PublicationAlbumDiscographyWorker) Timeout(*river.Job[persistence.PublicationAlbumDiscographyArgs]) time.Duration {
	return 10 * time.Minute
}

// NextRetry keeps provider retries on the same seconds-scale cadence as the
// automatic album worker and avoids River's quartic default.
func (*PublicationAlbumDiscographyWorker) NextRetry(job *river.Job[persistence.PublicationAlbumDiscographyArgs]) time.Time {
	attempt := 1
	if job != nil && job.Attempt > 1 {
		attempt = job.Attempt
	}
	delay := time.Duration(attempt) * publicationAutoAlbumRetryBase
	if delay > publicationAutoAlbumRetryMax {
		delay = publicationAutoAlbumRetryMax
	}
	return time.Now().Add(delay + publicationAutoAlbumRetryEpsilon)
}

func (worker *PublicationAlbumDiscographyWorker) Work(ctx context.Context, job *river.Job[persistence.PublicationAlbumDiscographyArgs]) error {
	if worker == nil || worker.fetch == nil || job == nil || job.Args.ApplyOperationID == uuid.Nil ||
		job.Args.Owner == uuid.Nil || job.Args.ArtistMBID == "" {
		return nil
	}
	args := job.Args
	args.JobID = job.ID
	args.Attempt = job.Attempt
	replan, err := worker.fetch.EnsureArtistDiscographyForDelivery(ctx, args)
	if errors.Is(err, persistence.ErrArtistDiscographyBusy) {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	if errors.Is(err, persistence.ErrArtistDiscographyOwnerStale) {
		return nil
	}
	if err == nil || replan {
		return worker.complete(ctx, args)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	finalAttempt := job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts
	if finalAttempt && errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	if finalAttempt {
		handoffCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, handoffErr := worker.fetch.FailArtistDiscographyHandoff(handoffCtx, args,
			"MusicBrainz artist discography request failed."); handoffErr != nil {
			// The provider owner must not be abandoned because the terminal
			// handoff transaction failed.
			return river.JobSnooze(publicationAutoAlbumTransientSnooze)
		}
		return nil
	}
	return err
}

func (worker *PublicationAlbumDiscographyWorker) complete(ctx context.Context, args persistence.PublicationAlbumDiscographyArgs) error {
	_, err := worker.fetch.CompleteArtistDiscographyHandoff(ctx, args)
	return err
}
