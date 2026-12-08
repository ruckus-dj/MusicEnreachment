package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// libraryArtworkArtistProjection re-reads the artist at delivery so stale jobs
// cannot resolve a photo for a removed or relinked artist.
type libraryArtworkArtistProjection interface {
	ReadLibraryArtist(context.Context, uuid.UUID) (*persistence.LibraryCatalogArtist, error)
}

type libraryArtistPhotoResolver interface {
	Resolve(context.Context, uuid.UUID) (service.LibraryArtistPhotoResponse, error)
}

type libraryArtworkEditionProvider interface {
	EnsureFront(context.Context, string) error
	EnsureGallery(context.Context, string) error
}

// libraryArtworkEditionDefaultSelector optionally applies automatic cover
// selection and embedding preparation once the front is definitive. It is an
// optional interface so narrow fixtures keep testing front/gallery fan-out only.
type libraryArtworkEditionDefaultSelector interface {
	SelectEditionDefaults(context.Context, string) error
}

type publicationAlbumArtworkCompleter interface {
	CompleteAutomaticAlbumArtwork(context.Context, persistence.AutomaticAlbumJobExecution, string, persistence.RiverInserter) error
}

type publicationAlbumArtworkFailureSettler interface {
	FailAutomaticAlbumArtwork(context.Context, persistence.AutomaticAlbumJobExecution, string) error
}

// LibraryArtistPhotoWorker resolves one exact artist's background photo on a
// dedicated queue. It re-checks the current artist binding at delivery so a
// removed or relinked artist never receives a photo for a stale identity.
type LibraryArtistPhotoWorker struct {
	river.WorkerDefaults[service.LibraryArtistPhotoArgs]
	projection libraryArtworkArtistProjection
	photos     libraryArtistPhotoResolver
}

func NewLibraryArtistPhotoWorker(
	projection libraryArtworkArtistProjection,
	photos libraryArtistPhotoResolver,
) *LibraryArtistPhotoWorker {
	return &LibraryArtistPhotoWorker{projection: projection, photos: photos}
}

func (worker *LibraryArtistPhotoWorker) Work(ctx context.Context, job *river.Job[service.LibraryArtistPhotoArgs]) error {
	if worker == nil || worker.projection == nil || worker.photos == nil || job == nil {
		return fmt.Errorf("library artist photo worker is unavailable")
	}
	args := job.Args
	if args.ArtistID == uuid.Nil || args.ArtistMBID == "" {
		return fmt.Errorf("library artist photo args are invalid")
	}
	artist, err := worker.projection.ReadLibraryArtist(ctx, args.ArtistID)
	if err != nil {
		return fmt.Errorf("read library artist photo eligibility: %w", err)
	}
	if artist == nil {
		return nil // Removed or hidden since enqueue.
	}
	if got := service.CanonicalMusicBrainzArtistMBIDFromLinks(artist.ProviderLinks); got == "" || got != args.ArtistMBID {
		return nil // The exact identity changed; the new sweep will enqueue it.
	}
	if _, err := worker.photos.Resolve(ctx, args.ArtistID); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("resolve library artist photo: %w", err)
	}
	return nil
}

var _ river.Worker[service.LibraryArtistPhotoArgs] = (*LibraryArtistPhotoWorker)(nil)

// LibraryEditionArtworkWorker downloads artwork for one exact edition, shared
// by background discovery and active publication workflows. Front and gallery
// are independent: one failure never hides the other's progress.
type LibraryEditionArtworkWorker struct {
	river.WorkerDefaults[service.LibraryEditionArtworkArgs]
	artwork libraryArtworkEditionProvider
	albums  publicationAlbumArtworkCompleter
	river   persistence.RiverInserter
}

func NewLibraryEditionArtworkWorker(artwork libraryArtworkEditionProvider) *LibraryEditionArtworkWorker {
	return &LibraryEditionArtworkWorker{artwork: artwork}
}

func (worker *LibraryEditionArtworkWorker) SetPublicationArtworkCompleter(albums publicationAlbumArtworkCompleter, client persistence.RiverInserter) {
	worker.albums = albums
	worker.river = client
}

// A complete gallery can contain hundreds of originals. River shutdown and
// rescue cancellation still propagate through ctx.
func (*LibraryEditionArtworkWorker) Timeout(*river.Job[service.LibraryEditionArtworkArgs]) time.Duration {
	return -1
}

func (worker *LibraryEditionArtworkWorker) Work(ctx context.Context, job *river.Job[service.LibraryEditionArtworkArgs]) error {
	if worker == nil || worker.artwork == nil || job == nil {
		return fmt.Errorf("library edition artwork worker is unavailable")
	}
	releaseMBID, ok := service.CanonicalMusicBrainzReleaseMBID(job.Args.ReleaseMBID)
	if !ok || releaseMBID != job.Args.ReleaseMBID {
		return river.JobCancel(errors.New("library edition artwork release MBID is invalid"))
	}
	frontErr := worker.artwork.EnsureFront(ctx, releaseMBID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var defaultsErr, handoffErr error
	var execution persistence.AutomaticAlbumJobExecution
	if job.JobRow != nil {
		execution = persistence.AutomaticAlbumJobExecution{ID: job.ID, Attempt: job.Attempt, AttemptedAt: job.AttemptedAt}
	}
	if frontErr == nil {
		if selector, ok := worker.artwork.(libraryArtworkEditionDefaultSelector); ok {
			if err := selector.SelectEditionDefaults(ctx, releaseMBID); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				defaultsErr = fmt.Errorf("select edition %s default cover: %w", releaseMBID, err)
			}
		}
		if defaultsErr == nil && worker.albums != nil {
			// A persisted front and its selected derivative can release first
			// publication before the remaining originals finish downloading.
			handoffErr = worker.albums.CompleteAutomaticAlbumArtwork(ctx, execution, releaseMBID, worker.river)
		}
	}
	galleryErr := worker.artwork.EnsureGallery(ctx, releaseMBID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if frontErr != nil {
		frontErr = fmt.Errorf("ensure edition %s front: %w", releaseMBID, frontErr)
	}
	if (frontErr != nil || defaultsErr != nil) && job.JobRow != nil && job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
		if settler, ok := worker.albums.(publicationAlbumArtworkFailureSettler); ok {
			handoffErr = errors.Join(handoffErr, settler.FailAutomaticAlbumArtwork(ctx, execution, releaseMBID))
		}
	}
	if galleryErr != nil {
		galleryErr = fmt.Errorf("ensure edition %s gallery: %w", releaseMBID, galleryErr)
	}
	if handoffErr != nil && job.JobRow != nil && job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	return errors.Join(frontErr, defaultsErr, handoffErr, galleryErr)
}

var _ river.Worker[service.LibraryEditionArtworkArgs] = (*LibraryEditionArtworkWorker)(nil)
