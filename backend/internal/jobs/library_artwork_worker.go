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

// libraryArtworkArtistProjection is the DB-derived artwork view. Every method is
// re-read at delivery so an artist removed, hidden, or relinked after enqueue
// receives no provider work.
type libraryArtworkArtistProjection interface {
	ReadLibraryArtist(context.Context, uuid.UUID) (*persistence.LibraryCatalogArtist, error)
	ReadLibraryArtistCoverArtReleaseMBIDs(context.Context, uuid.UUID) ([]string, error)
	ReadCoverArtArchiveReleaseStatuses(context.Context, []string) (map[string]persistence.CoverArtArchiveRelease, error)
	CoverArtArchiveGalleryEligible(context.Context, string) (bool, error)
}

type libraryArtistDiscographyEnsurer interface {
	EnsureArtistDiscography(context.Context, string) error
}

type libraryArtistPhotoResolver interface {
	Resolve(context.Context, uuid.UUID) (service.LibraryArtistPhotoResponse, error)
}

type libraryArtistEditionEnqueuer interface {
	EnqueueEdition(context.Context, string) error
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

type libraryArtworkDispatcher interface {
	DispatchPage(context.Context, int) error
}

// LibraryArtworkDispatchWorker advances one durable backfill page. The page job
// enqueues its own next offset, so a process stop leaves the next page in River
// rather than only in memory.
type LibraryArtworkDispatchWorker struct {
	river.WorkerDefaults[service.LibraryArtworkDispatchArgs]
	dispatcher libraryArtworkDispatcher
}

func NewLibraryArtworkDispatchWorker(dispatcher libraryArtworkDispatcher) *LibraryArtworkDispatchWorker {
	return &LibraryArtworkDispatchWorker{dispatcher: dispatcher}
}

func (worker *LibraryArtworkDispatchWorker) Work(ctx context.Context, job *river.Job[service.LibraryArtworkDispatchArgs]) error {
	if worker == nil || worker.dispatcher == nil || job == nil {
		return fmt.Errorf("library artwork dispatch worker is unavailable")
	}
	return worker.dispatcher.DispatchPage(ctx, job.Args.Offset)
}

var _ river.Worker[service.LibraryArtworkDispatchArgs] = (*LibraryArtworkDispatchWorker)(nil)

// LibraryArtistArtworkWorker warms one exact artist: complete MusicBrainz
// discography, then only the edition work whose status still needs a provider
// answer. Photo resolution runs as a separate job so a slow or failing provider
// lookup cannot hold the discovery slot.
type LibraryArtistArtworkWorker struct {
	river.WorkerDefaults[service.LibraryArtistArtworkArgs]
	projection  libraryArtworkArtistProjection
	discography libraryArtistDiscographyEnsurer
	editions    libraryArtistEditionEnqueuer
}

func NewLibraryArtistArtworkWorker(
	projection libraryArtworkArtistProjection,
	discography libraryArtistDiscographyEnsurer,
	editions libraryArtistEditionEnqueuer,
) *LibraryArtistArtworkWorker {
	return &LibraryArtistArtworkWorker{
		projection: projection, discography: discography, editions: editions,
	}
}

// A complete discography can span many provider pages and exceed River's
// default deadline. Cancellation and shutdown still propagate through ctx.
func (*LibraryArtistArtworkWorker) Timeout(*river.Job[service.LibraryArtistArtworkArgs]) time.Duration {
	return -1
}

func (worker *LibraryArtistArtworkWorker) Work(ctx context.Context, job *river.Job[service.LibraryArtistArtworkArgs]) error {
	if worker == nil || worker.projection == nil || worker.discography == nil ||
		worker.editions == nil || job == nil {
		return fmt.Errorf("library artist artwork worker is unavailable")
	}
	args := job.Args
	if args.ArtistID == uuid.Nil || args.ArtistMBID == "" {
		return fmt.Errorf("library artist artwork args are invalid")
	}
	artist, err := worker.projection.ReadLibraryArtist(ctx, args.ArtistID)
	if err != nil {
		return fmt.Errorf("read library artist artwork eligibility: %w", err)
	}
	if artist == nil {
		return nil // Removed or hidden since enqueue.
	}
	if got := service.CanonicalMusicBrainzArtistMBIDFromLinks(artist.ProviderLinks); got == "" || got != args.ArtistMBID {
		return nil // The exact identity changed; the new sweep will enqueue it.
	}
	problems := make([]error, 0)
	discographyBusy := false
	if err := worker.discography.EnsureArtistDiscography(ctx, args.ArtistMBID); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// The projection also returns exact source-linked local editions while
		// the provider discography is incomplete. Keep that work moving and let
		// the joined error retry only the failed provider branch.
		if errors.Is(err, persistence.ErrArtistDiscographyBusy) {
			discographyBusy = true
		} else {
			problems = append(problems, fmt.Errorf("ensure library artist discography: %w", err))
		}
	}
	releaseMBIDs, err := worker.projection.ReadLibraryArtistCoverArtReleaseMBIDs(ctx, args.ArtistID)
	if err != nil {
		problems = append(problems, fmt.Errorf("read library artist artwork editions: %w", err))
		return errors.Join(problems...)
	}
	canonicalMBIDs := make([]string, 0, len(releaseMBIDs))
	seen := make(map[string]struct{}, len(releaseMBIDs))
	for _, raw := range releaseMBIDs {
		releaseMBID, ok := service.CanonicalMusicBrainzReleaseMBID(raw)
		if !ok {
			continue
		}
		if _, duplicate := seen[releaseMBID]; duplicate {
			continue
		}
		seen[releaseMBID] = struct{}{}
		canonicalMBIDs = append(canonicalMBIDs, releaseMBID)
	}
	// One bounded status read replaces a per-edition query for a full
	// discography. Missing rows stay unchecked and therefore remain pending.
	statuses, err := worker.projection.ReadCoverArtArchiveReleaseStatuses(ctx, canonicalMBIDs)
	if err != nil {
		problems = append(problems, fmt.Errorf("read library artist artwork statuses: %w", err))
		return errors.Join(problems...)
	}
	for _, releaseMBID := range canonicalMBIDs {
		state, found := statuses[releaseMBID]
		if !found {
			state = persistence.CoverArtArchiveRelease{
				ReleaseMBID: releaseMBID, FrontStatus: persistence.CoverArtArchiveUnchecked,
				GalleryStatus: persistence.CoverArtArchiveUnchecked,
			}
		}
		needsWork := state.FrontStatus == persistence.CoverArtArchiveUnchecked
		if !needsWork && state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete {
			eligible, err := worker.projection.CoverArtArchiveGalleryEligible(ctx, releaseMBID)
			if err != nil {
				problems = append(problems, fmt.Errorf("read edition %s gallery eligibility: %w", releaseMBID, err))
				continue
			}
			needsWork = eligible
		}
		if !needsWork {
			continue
		}
		if err := worker.editions.EnqueueEdition(ctx, releaseMBID); err != nil {
			problems = append(problems, fmt.Errorf("enqueue edition %s artwork: %w", releaseMBID, err))
		}
	}
	if len(problems) == 0 && discographyBusy {
		return river.JobSnooze(5 * time.Second)
	}
	return errors.Join(problems...)
}

var _ river.Worker[service.LibraryArtistArtworkArgs] = (*LibraryArtistArtworkWorker)(nil)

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

// NewLibraryArtworkDispatchPeriodicJob starts the durable DB-derived backfill
// sweep at boot and then on its bounded cadence. The root insert is unique for
// the dispatch period, so the shorter tick cannot pile up overlapping sweeps.
func NewLibraryArtworkDispatchPeriodicJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(service.LibraryArtworkDispatchInterval),
		service.LibraryArtworkDispatchInsert,
		&river.PeriodicJobOpts{ID: "library-artwork-dispatch", RunOnStart: true},
	)
}
