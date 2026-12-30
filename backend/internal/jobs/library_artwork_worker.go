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
	ResolveBoundArtistPhoto(context.Context, uuid.UUID, string) (service.LibraryArtistPhotoResponse, error)
}

type libraryArtworkEditionProvider interface {
	RefreshFront(context.Context, string) error
	EnsureFront(context.Context, string) error
	EnsureGallery(context.Context, string) error
}

type libraryArtworkEditionDeliveryProvider interface {
	EnsureEditionFront(context.Context, string) (service.EditionArtworkFrontAttempts, error)
	EnsureEditionGallery(context.Context, string, service.EditionArtworkFrontAttempts) error
}

type libraryArtworkEditionTurnProvider interface {
	EnsureEditionFront(context.Context, string) (service.EditionArtworkFrontAttempts, error)
	ReadEditionArtworkFrontPhase(context.Context, string, persistence.ReleaseArtworkExecution) (prepared, attempted bool, err error)
	MarkEditionArtworkFrontAttempted(context.Context, string, persistence.ReleaseArtworkExecution, bool) error
	EnsureEditionGalleryTurn(context.Context, string, service.EditionArtworkFrontAttempts, persistence.ReleaseArtworkExecution) error
}

var _ libraryArtworkEditionTurnProvider = (*service.ProviderArtwork)(nil)

type libraryArtworkGalleryRetryProvider interface {
	EnsureEditionGalleryRetryTurn(context.Context, string, persistence.ReleaseArtworkExecution) error
}

var _ libraryArtworkGalleryRetryProvider = (*service.ProviderArtwork)(nil)

// libraryArtworkEditionDefaultSelector optionally applies automatic cover
// selection and embedding preparation once the front is definitive. It is an
// optional interface so narrow fixtures keep testing front/gallery fan-out only.
type libraryArtworkEditionDefaultSelector interface {
	SelectEditionDefaults(context.Context, string) error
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
	if _, err := worker.photos.ResolveBoundArtistPhoto(ctx, args.ArtistID, args.ArtistMBID); err != nil {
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
}

func NewLibraryEditionArtworkWorker(artwork libraryArtworkEditionProvider) *LibraryEditionArtworkWorker {
	return &LibraryEditionArtworkWorker{artwork: artwork}
}

const (
	libraryEditionArtworkFrontTimeout   = 2 * time.Minute
	libraryEditionArtworkGalleryTimeout = 5 * time.Minute
)

// Keep River's deadline outside the phase deadlines so bounded resume
// checkpoints can finish after a phase is cancelled.
func (*LibraryEditionArtworkWorker) Timeout(*river.Job[service.LibraryEditionArtworkArgs]) time.Duration {
	return libraryEditionArtworkFrontTimeout + libraryEditionArtworkGalleryTimeout +
		20*time.Second
}

func (worker *LibraryEditionArtworkWorker) Work(ctx context.Context, job *river.Job[service.LibraryEditionArtworkArgs]) error {
	if worker == nil || worker.artwork == nil || job == nil {
		return fmt.Errorf("library edition artwork worker is unavailable")
	}
	releaseMBID, ok := service.CanonicalMusicBrainzReleaseMBID(job.Args.ReleaseMBID)
	if !ok || releaseMBID != job.Args.ReleaseMBID {
		return river.JobCancel(errors.New("library edition artwork release MBID is invalid"))
	}
	if job.Args.GalleryRetry != nil || job.Args.GalleryRetryReleaseID != nil {
		hasOwner := job.Args.GalleryRetryReleaseID != nil && *job.Args.GalleryRetryReleaseID != uuid.Nil
		if job.Args.FrontOnly || len(job.Args.GalleryRetry) == 0 || !hasOwner {
			return river.JobCancel(errors.New("library edition artwork gallery retry scope is invalid"))
		}
		delivery, ok := worker.artwork.(libraryArtworkGalleryRetryProvider)
		if !ok {
			return errors.New("library edition artwork gallery retry provider is unavailable")
		}
		execution, err := artworkDeliveryExecution(job)
		if err != nil {
			return err
		}
		return workGalleryRetryTurn(ctx, releaseMBID, delivery, execution)
	}
	if job.Args.FrontOnly {
		frontCtx, cancel := context.WithTimeout(ctx, libraryEditionArtworkFrontTimeout)
		defer cancel()
		err := worker.artwork.RefreshFront(frontCtx, releaseMBID)
		if ctx.Err() == nil {
			if deferred := snoozeArtworkOriginalClaim(err); deferred != nil {
				return deferred
			}
		}
		return err
	}
	if delivery, ok := worker.artwork.(libraryArtworkEditionTurnProvider); ok && job.JobRow != nil {
		execution, err := artworkDeliveryExecution(job)
		if err != nil {
			return err
		}
		return worker.workTurn(ctx, releaseMBID, delivery, execution)
	}
	ensureFront, ensureGallery := worker.artwork.EnsureFront, worker.artwork.EnsureGallery
	if delivery, ok := worker.artwork.(libraryArtworkEditionDeliveryProvider); ok {
		var attempts service.EditionArtworkFrontAttempts
		ensureFront = func(ctx context.Context, mbid string) error {
			var err error
			attempts, err = delivery.EnsureEditionFront(ctx, mbid)
			return err
		}
		ensureGallery = func(ctx context.Context, mbid string) error {
			return delivery.EnsureEditionGallery(ctx, mbid, attempts)
		}
	}
	frontErr := worker.prepareFront(ctx, releaseMBID, ensureFront)
	if errors.Is(frontErr, persistence.ErrMediaHandoff) || errors.Is(frontErr, persistence.ErrMediaStorage) {
		return frontErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	galleryCtx, cancel := context.WithTimeout(ctx, libraryEditionArtworkGalleryTimeout)
	defer cancel()
	galleryErr := ensureGallery(galleryCtx, releaseMBID)
	galleryErr = errors.Join(galleryErr, galleryCtx.Err())
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if galleryErr != nil {
		galleryErr = fmt.Errorf("ensure edition %s gallery: %w", releaseMBID, galleryErr)
	}
	if deferred := snoozeArtworkOriginalClaim(frontErr, galleryErr); deferred != nil {
		return deferred
	}
	return errors.Join(frontErr, galleryErr)
}

func artworkDeliveryExecution(job *river.Job[service.LibraryEditionArtworkArgs]) (persistence.ReleaseArtworkExecution, error) {
	if job.JobRow == nil || job.ID <= 0 || job.AttemptedAt == nil || job.AttemptedAt.IsZero() {
		return persistence.ReleaseArtworkExecution{}, errors.New("library edition artwork delivery is missing its execution identity")
	}
	return persistence.ReleaseArtworkExecution{JobID: job.ID, AttemptedAt: *job.AttemptedAt}, nil
}

func workGalleryRetryTurn(
	ctx context.Context,
	mbid string,
	delivery libraryArtworkGalleryRetryProvider,
	execution persistence.ReleaseArtworkExecution,
) error {
	galleryCtx, cancel := context.WithTimeout(ctx, libraryEditionArtworkGalleryTimeout)
	defer cancel()
	err := delivery.EnsureEditionGalleryRetryTurn(galleryCtx, mbid, execution)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if continuation, yielded := err.(service.EditionArtworkGalleryContinuation); yielded {
		return snoozeArtworkGalleryTurn(continuation)
	}
	if err := errors.Join(err, galleryCtx.Err()); err != nil {
		return fmt.Errorf("ensure edition %s gallery retry turn: %w", mbid, err)
	}
	return nil
}

func (worker *LibraryEditionArtworkWorker) workTurn(ctx context.Context, mbid string, delivery libraryArtworkEditionTurnProvider, execution persistence.ReleaseArtworkExecution) error {
	var attempts service.EditionArtworkFrontAttempts
	prepared, attempted, err := delivery.ReadEditionArtworkFrontPhase(ctx, mbid, execution)
	if err != nil {
		return fmt.Errorf("read edition %s front preparation: %w", mbid, err)
	}
	var frontErr error
	prepare := func() error {
		return worker.prepareFront(ctx, mbid, func(ctx context.Context, mbid string) error {
			var err error
			attempts, err = delivery.EnsureEditionFront(ctx, mbid)
			return err
		})
	}
	if !prepared && !attempted {
		frontErr = prepare()
		if errors.Is(frontErr, persistence.ErrMediaHandoff) || errors.Is(frontErr, persistence.ErrMediaStorage) {
			return frontErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := delivery.MarkEditionArtworkFrontAttempted(ctx, mbid, execution, frontErr == nil); err != nil {
			return errors.Join(frontErr, fmt.Errorf("mark edition %s front preparation: %w", mbid, err))
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	galleryCtx, cancel := context.WithTimeout(ctx, libraryEditionArtworkGalleryTimeout)
	defer cancel()
	galleryErr := delivery.EnsureEditionGalleryTurn(galleryCtx, mbid, attempts, execution)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Only the explicit continuation outcome is free. An error that happens to
	// wrap a continuation (for example alongside a failed write) still retries.
	continuation, yielded := galleryErr.(service.EditionArtworkGalleryContinuation)
	if !yielded {
		if err := errors.Join(galleryErr, galleryCtx.Err()); err != nil {
			return errors.Join(frontErr, fmt.Errorf("ensure edition %s gallery turn: %w", mbid, err))
		}
	}

	if yielded {
		// Respect the committed gallery handoff even if front preparation
		// failed. Retrying now would spend ordinary attempts on each original
		// and recovery would interpret terminal exhaustion as an owed handoff.
		return snoozeArtworkGalleryTurn(continuation)
	}
	if !prepared && attempted {
		// Front previously failed. Recheck it once the gallery is no
		// longer owed, so a persistent failure receives ordinary retries.
		frontErr = prepare()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if frontWait := snoozeArtworkOriginalClaim(frontErr); frontWait != nil && !errors.Is(frontErr, context.DeadlineExceeded) {
		return frontWait
	}
	return frontErr
}

func snoozeArtworkGalleryTurn(continuation service.EditionArtworkGalleryContinuation) error {
	const immediateTurn = 100 * time.Millisecond
	delay := continuation.WakeAfter
	if delay <= 0 && !continuation.WakeAt.IsZero() {
		delay = time.Until(continuation.WakeAt)
	}
	return snoozeDelivery(max(immediateTurn, delay), service.ErrProviderArtworkPending)
}

// Wait for the persisted claim lease or retry deadline on this same job
// rather than burning River's ordinary delivery attempts.
func snoozeArtworkOriginalClaim(causes ...error) error {
	const expiryBuffer = time.Second
	var latest time.Time
	var reason error
	for _, cause := range causes {
		if busy, ok := errors.AsType[persistence.CoverArtOriginalRequestBusyError](cause); ok && busy.ExpiresAt.After(latest) {
			latest, reason = busy.ExpiresAt, busy
		}
		if notDue, ok := errors.AsType[persistence.CoverArtOriginalRequestNotDueError](cause); ok && notDue.RetryAt.After(latest) {
			latest, reason = notDue.RetryAt, notDue
		}
	}
	if latest.IsZero() {
		return nil
	}
	return snoozeDelivery(max(expiryBuffer, time.Until(latest)+expiryBuffer), reason)
}

func (worker *LibraryEditionArtworkWorker) prepareFront(
	ctx context.Context,
	releaseMBID string,
	ensureFront func(context.Context, string) error,
) error {
	frontCtx, cancel := context.WithTimeout(ctx, libraryEditionArtworkFrontTimeout)
	defer cancel()
	if err := ensureFront(frontCtx, releaseMBID); err != nil || frontCtx.Err() != nil {
		return fmt.Errorf("ensure edition %s front: %w", releaseMBID, errors.Join(err, frontCtx.Err()))
	}
	if selector, ok := worker.artwork.(libraryArtworkEditionDefaultSelector); ok {
		if err := selector.SelectEditionDefaults(frontCtx, releaseMBID); err != nil || frontCtx.Err() != nil {
			return fmt.Errorf("select edition %s default cover: %w", releaseMBID, errors.Join(err, frontCtx.Err()))
		}
	}
	return nil
}

var _ river.Worker[service.LibraryEditionArtworkArgs] = (*LibraryEditionArtworkWorker)(nil)
