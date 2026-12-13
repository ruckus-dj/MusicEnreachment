package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artwork"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// ErrProviderArtworkPending means the archive has not provided a complete,
// usable answer yet. A definitive empty listing or missing front is not pending.
var ErrProviderArtworkPending = errors.New("provider artwork has not finished downloading")

var ErrProviderArtworkNoEdition = errors.New("release has no linked provider edition")

// RetryReleaseFront requests only the exact provider download. It never
// selects a cover or submits publication/republication work.
func (service *ProviderArtwork) RetryReleaseFront(ctx context.Context, releaseID uuid.UUID) error {
	scheduler, ok := service.editions.(interface {
		RequestEditionFront(context.Context, string) error
	})
	if !ok {
		return errors.New("provider front artwork scheduler is unavailable")
	}
	mbid, linked, err := service.store.ReadReleaseMusicBrainzReleaseID(ctx, releaseID)
	if err != nil {
		return err
	}
	if !linked {
		return ErrProviderArtworkNoEdition
	}
	return scheduler.RequestEditionFront(ctx, mbid)
}

// errProviderArtworkInvalidOriginal marks a deterministic encoding failure of a
// fully assembled original. Unlike a cancelled decode, it makes any older
// resumable prefix untrustworthy.
var errProviderArtworkInvalidOriginal = errors.New("provider artwork original is invalid")

type providerArtworkStore interface {
	ReadCoverArtArchiveRelease(context.Context, string) (persistence.CoverArtArchiveRelease, error)
	ReadCoverArtArchiveFront(context.Context, string) (persistence.CoverArtArchiveFront, error)
	ReadCoverArtArchiveImage(context.Context, string, string) (persistence.CoverArtArchiveImage, error)
	SaveCoverArtArchiveFront(context.Context, string, string, []byte, string) error
	LinkCoverArtArchiveFront(context.Context, string, string, string) error
	MarkCoverArtArchiveFrontAbsent(context.Context, string) error
	RecordCoverArtArchiveFrontError(context.Context, string, string) error
	SaveCoverArtArchiveGalleryCandidates(context.Context, string, []persistence.CoverArtArchiveImage) error
	SaveCoverArtArchiveImageData(context.Context, string, string, []byte, string, bool) error
	CompleteCoverArtArchiveGallery(context.Context, string) error
	RecordCoverArtArchiveGalleryError(context.Context, string, string) error
	RecordCoverArtArchiveImageError(context.Context, string, string, string) error
	ReadReleaseMusicBrainzReleaseID(context.Context, uuid.UUID) (string, bool, error)
	ReadReleaseCover(context.Context, uuid.UUID) (persistence.ReleaseCover, error)
	CoverArtArchiveGalleryEligible(context.Context, string) (bool, error)
}

// providerArtworkEditionReleaseReader projects local releases bound to one exact
// edition. It is optional so narrow unit fixtures do not need every query.
type providerArtworkEditionReleaseReader interface {
	ReadLibraryReleaseIDsForMusicBrainzRelease(context.Context, string) ([]uuid.UUID, error)
}

type providerArtworkClient interface {
	ListImages(context.Context, string) ([]coverart.Image, error)
	DownloadFrontWithCache(context.Context, string, io.Writer, func(context.Context, string, string) (bool, error)) (coverart.Result, error)
	DownloadImage(context.Context, string, string, io.Writer) (coverart.Result, error)
}

// providerArtworkOptionsClient is the durable-progress-capable client. Narrow
// fixtures and older fakes keep implementing providerArtworkClient only.
type providerArtworkOptionsClient interface {
	DownloadFrontWithOptions(context.Context, string, io.Writer, coverart.Options) (coverart.Result, error)
	DownloadImageWithOptions(context.Context, string, string, io.Writer, coverart.Options) (coverart.Result, error)
}

// providerArtworkResumeStore is optional so existing narrow store fixtures do
// not need to implement durable progress.
type providerArtworkResumeStore interface {
	ReadCoverArtArchiveResume(context.Context, string, string, string) (persistence.CoverArtArchiveResume, bool, error)
	SaveCoverArtArchiveResume(context.Context, string, persistence.CoverArtArchiveResume) error
	DeleteCoverArtArchiveResume(context.Context, string, string) error
	DeleteExpiredCoverArtArchiveResumes(context.Context, time.Time) error
}

const (
	artworkResumeSaveTimeout     = 2 * time.Second
	artworkResumeCleanupInterval = time.Hour
)

type releaseArtworkRequester interface {
	RequestEdition(context.Context, string) error
}

const cachedProviderFrontCandidateID = "provider-front"

type providerArtworkFlight struct {
	done chan struct{}
	err  error
}

// ProviderArtwork downloads and caches artwork by exact MusicBrainz edition.
// Its reader methods never talk to the network or select publication covers.
type ProviderArtwork struct {
	store       providerArtworkStore
	originals   providerArtworkOriginalStore
	client      providerArtworkClient
	acquisition *ReleaseCoverAcquisition
	editions    releaseArtworkRequester
	derivatives publicationCoverDerivativeEnsurer
	releaseURLs releaseArtworkURLReader
	appleMusic  appleMusicCoverDownloader
	transfers   chan struct{}
	previews    chan struct{}
	mu          sync.Mutex
	flights     map[string]*providerArtworkFlight
	// resumeCleanupAt is guarded by mu and throttles expired-prefix cleanup.
	resumeCleanupAt time.Time
}

func NewProviderArtwork(repository *persistence.LibraryRepository, client *coverart.Client, editions *ReleaseArtworkScheduler) *ProviderArtwork {
	service := newProviderArtwork(repository, client)
	service.originals = repository
	service.editions = editions
	service.acquisition = NewReleaseCoverAcquisition(repository, NewReleaseCoverResolver(repository, service))
	return service
}

func newProviderArtwork(store providerArtworkStore, client providerArtworkClient) *ProviderArtwork {
	return &ProviderArtwork{
		store: store, client: client, transfers: make(chan struct{}, 3), previews: make(chan struct{}, 1),
		flights: make(map[string]*providerArtworkFlight),
	}
}

// WithPublicationCoverDerivatives shares the application-wide bounded preparer.
// Artwork reads never prepare; only an actual selection or publication request
// does.
func (service *ProviderArtwork) WithPublicationCoverDerivatives(derivatives publicationCoverDerivativeEnsurer) *ProviderArtwork {
	service.derivatives = derivatives
	if service.acquisition != nil {
		service.acquisition.WithPublicationCoverDerivatives(derivatives)
	}
	return service
}

// EnsureFront stores the exact edition's original front or explicit absence.
func (service *ProviderArtwork) EnsureFront(ctx context.Context, mbid string) error {
	mbid, err := artworkReleaseID(mbid)
	if err != nil {
		return err
	}
	service.cleanupArtworkResumes(ctx)
	return service.once(ctx, "front:"+mbid, func() error {
		state, err := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
		if err != nil || !shouldCheckProviderFront(state, time.Now()) {
			return err
		}
		found, unresolved, writeErr := service.ensureAppleMusicFront(ctx, mbid)
		if found || writeErr != nil {
			return writeErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		ctx, cancel := artworkOriginalWorkContext(ctx)
		defer cancel()
		data, result, err := service.download(ctx, func(destination io.Writer) (coverart.Result, error) {
			return service.downloadFront(ctx, mbid, destination, func(ctx context.Context, imageID, mime string) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				err := service.store.LinkCoverArtArchiveFront(ctx, mbid, imageID, mime)
				if errors.Is(err, persistence.ErrCoverArtArchiveImageNotFound) {
					return false, nil
				}
				return err == nil, err
			})
		})
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			if ctx.Err() == nil && result.OriginalRequest == nil && artworkOriginalAdmissionDenied(err) {
				// Another worker can commit the front between our initial read
				// and admission, even before a redirect proves a numbered image.
				current, readErr := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
				if readErr != nil {
					return errors.Join(err, readErr)
				}
				if current.FrontStatus == persistence.CoverArtArchiveFrontPresent {
					return nil
				}
			}
			if _, busy := errors.AsType[persistence.CoverArtOriginalRequestBusyError](err); busy {
				return err
			}
			finishErr := service.finishArtworkDownloadFailure(ctx, mbid, data, result, errors.Is(err, errProviderArtworkInvalidOriginal))
			if ctx.Err() == nil {
				return errors.Join(err, finishErr, service.store.RecordCoverArtArchiveFrontError(ctx, mbid, "Cover Art Archive front download failed"))
			}
			return errors.Join(err, finishErr)
		}
		if !result.Found {
			service.discardArtworkResume(ctx, mbid, result.OriginalID)
			if err := finishArtworkOriginal(ctx, result, false); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if unresolved != nil {
				return errors.Join(unresolved, service.store.RecordCoverArtArchiveFrontError(ctx, mbid, "exact edition Apple Music artwork check failed"))
			}
			return service.store.MarkCoverArtArchiveFrontAbsent(ctx, mbid)
		}
		if result.Reused {
			service.discardArtworkResume(ctx, mbid, result.OriginalID)
			return finishArtworkOriginal(ctx, result, false)
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(err, finishArtworkOriginal(ctx, result, false))
		}
		if err := service.store.SaveCoverArtArchiveFront(ctx, mbid, result.OriginalID, data, result.MIME); err != nil {
			return errors.Join(err, finishArtworkOriginal(ctx, result, false))
		}
		finishErr := finishArtworkOriginal(ctx, result, true)
		if err := ctx.Err(); err != nil {
			return errors.Join(err, finishErr)
		}
		service.discardArtworkResume(ctx, mbid, result.OriginalID)
		return finishErr
	})
}

func shouldCheckProviderFront(state persistence.CoverArtArchiveRelease, now time.Time) bool {
	switch state.FrontStatus {
	case persistence.CoverArtArchiveUnchecked:
		return true
	case persistence.CoverArtArchiveFrontAbsent:
		return !state.FrontAbsenceVerified || state.FrontError != nil ||
			state.FrontCheckedAt == nil || !now.Before(state.FrontCheckedAt.Add(persistence.CoverArtArchiveFrontAbsentTTL))
	default:
		return false
	}
}

// EnsureGallery caches originals only for source-linked editions. Successfully
// downloaded images survive a failed or interrupted gallery attempt.
func (service *ProviderArtwork) EnsureGallery(ctx context.Context, mbid string) error {
	mbid, err := artworkReleaseID(mbid)
	if err != nil {
		return err
	}
	service.cleanupArtworkResumes(ctx)
	return service.once(ctx, "gallery:"+mbid, func() error {
		ctx, cancel := artworkOriginalWorkContext(ctx)
		defer cancel()
		eligible, err := service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
		if err != nil || !eligible {
			return err
		}
		state, err := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
		if err != nil || state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete {
			return err
		}
		return service.downloadGallery(ctx, mbid)
	})
}

func (service *ProviderArtwork) downloadGallery(ctx context.Context, mbid string) (failure error) {
	var deferred persistence.CoverArtOriginalRequestBusyError
	defer func() {
		if failure != nil && ctx.Err() == nil {
			failure = errors.Join(failure, service.store.RecordCoverArtArchiveGalleryError(ctx, mbid, "Cover Art Archive gallery download failed"))
		}
		if !deferred.ExpiresAt.IsZero() {
			failure = errors.Join(failure, deferred)
		}
	}()
	if err := service.takeTransfer(ctx); err != nil {
		return err
	}
	list, err := service.client.ListImages(ctx, mbid)
	<-service.transfers
	if err != nil {
		return fmt.Errorf("read provider artwork gallery: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	eligible, err := service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
	if err != nil || !eligible {
		return err
	}
	candidates := make([]persistence.CoverArtArchiveImage, 0, len(list))
	for _, entry := range list {
		candidates = append(candidates, persistence.CoverArtArchiveImage{
			ID: entry.ID, Front: entry.Front, Back: entry.Back, Types: entry.Types,
			Comment: entry.Comment,
		})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := service.store.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, candidates); err != nil {
		return err
	}
	state, err := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil {
		return err
	}
	var firstFailure error
	for _, entry := range state.Images {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Cached {
			continue
		}
		eligible, err := service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
		if err != nil || !eligible {
			return err
		}
		data, result, err := service.download(ctx, func(destination io.Writer) (coverart.Result, error) {
			return service.downloadImage(ctx, mbid, entry.ID, destination)
		})
		if err == nil {
			err = ctx.Err()
		}
		if err == nil && !result.Found {
			err = errors.New("listed artwork original is not available")
		}
		if err != nil {
			if ctx.Err() == nil && result.OriginalRequest == nil && artworkOriginalAdmissionDenied(err) {
				// Gallery readiness accepts an already committed image for the
				// listed ID, even if a separate front lookup could not reuse it.
				current, readErr := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
				if readErr != nil {
					return errors.Join(err, readErr)
				}
				if slices.ContainsFunc(current.Images, func(image persistence.CoverArtArchiveImage) bool {
					return image.ID == entry.ID && image.Cached
				}) {
					continue
				}
			}
			if busy, ok := errors.AsType[persistence.CoverArtOriginalRequestBusyError](err); ok {
				if busy.ExpiresAt.After(deferred.ExpiresAt) {
					deferred = busy
				}
				continue
			}
			finishErr := service.finishArtworkDownloadFailure(ctx, mbid, data, result, errors.Is(err, errProviderArtworkInvalidOriginal))
			if ctx.Err() != nil {
				return errors.Join(ctx.Err(), finishErr)
			}
			if writeErr := service.store.RecordCoverArtArchiveImageError(ctx, mbid, entry.ID, "Cover Art Archive original download failed"); writeErr != nil {
				return errors.Join(err, finishErr, writeErr)
			}
			if firstFailure == nil {
				firstFailure = fmt.Errorf("download gallery image %s: %w", entry.ID, err)
			}
			if finishErr != nil {
				firstFailure = errors.Join(firstFailure, finishErr)
			}
			continue
		}
		eligible, err = service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
		if err != nil || !eligible {
			return errors.Join(err, finishArtworkOriginal(ctx, result, false))
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(err, finishArtworkOriginal(ctx, result, false))
		}
		proven := result.OriginalID == entry.ID
		if err := service.store.SaveCoverArtArchiveImageData(ctx, mbid, entry.ID, data, result.MIME, proven); err != nil {
			return errors.Join(err, finishArtworkOriginal(ctx, result, false))
		}
		// Unproven gallery bytes are usable as a gallery image but cannot
		// satisfy an exact /front lookup for the same numeric original.
		finishErr := finishArtworkOriginal(ctx, result, proven)
		if err := ctx.Err(); err != nil {
			return errors.Join(err, finishErr)
		}
		service.discardArtworkResume(ctx, mbid, entry.ID)
		if finishErr != nil {
			return finishErr
		}
	}
	if firstFailure != nil || !deferred.ExpiresAt.IsZero() {
		return firstFailure
	}
	eligible, err = service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
	if err != nil || !eligible {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return service.store.CompleteCoverArtArchiveGallery(ctx, mbid)
}

// publicationArtworkPreparationTimeout bounds interactive cover preparation.
const publicationArtworkPreparationTimeout = 20 * time.Second

// PrepareForPublication requests any missing exact-edition artwork without
// waiting for the download. It selects a default only from saved artwork.
func (service *ProviderArtwork) PrepareForPublication(ctx context.Context, releaseID uuid.UUID) error {
	bounded, cancel := context.WithTimeout(ctx, publicationArtworkPreparationTimeout)
	defer cancel()
	return service.prepareForPublication(bounded, releaseID)
}

func (service *ProviderArtwork) prepareForPublication(bounded context.Context, releaseID uuid.UUID) error {
	mbid, linked, err := service.store.ReadReleaseMusicBrainzReleaseID(bounded, releaseID)
	if err != nil {
		return err
	}
	if linked {
		state, err := service.store.ReadCoverArtArchiveRelease(bounded, mbid)
		if err != nil {
			return err
		}
		if shouldCheckProviderFront(state, time.Now()) {
			if service.editions == nil {
				return errors.New("release artwork scheduler is unavailable")
			}
			if err := service.editions.RequestEdition(bounded, mbid); err != nil {
				return fmt.Errorf("request release artwork: %w", err)
			}
			return ErrProviderArtworkPending
		}
	}
	current, stillLinked, err := service.store.ReadReleaseMusicBrainzReleaseID(bounded, releaseID)
	if err != nil {
		return err
	}
	if current != mbid || linked != stillLinked {
		return ErrProviderArtworkPending
	}
	if err := service.acquisition.ensureForEdition(bounded, releaseID, mbid); err != nil {
		return err
	}
	if linked {
		state, err := service.store.ReadCoverArtArchiveRelease(bounded, mbid)
		if err != nil {
			return err
		}
		cover, err := service.store.ReadReleaseCover(bounded, releaseID)
		if err != nil {
			return err
		}
		if cover.SelectedGeneration == nil {
			if cover.PendingGeneration != nil {
				return ErrProviderArtworkPending
			}
			if state.FrontStatus == persistence.CoverArtArchiveFrontPresent {
				front, err := service.store.ReadCoverArtArchiveFront(bounded, mbid)
				if err != nil {
					return err
				}
				// An archived original can be larger than publication accepts.
				// The normal resolver already tried saved source artwork and
				// recorded a warning when it could not supply a cover.
				if _, _, _, inspectErr := artwork.Inspect(front.Data); !errors.Is(inspectErr, artwork.ErrDimensionsExceeded) {
					return ErrProviderArtworkPending
				}
			}
		}
	}
	if err := service.ensureSelectedCoverDerivative(bounded, releaseID); err != nil {
		return err
	}
	return nil
}

// SelectEditionDefaults runs only after the exact-edition front is definitive.
// For every visible local release currently bound to that edition it applies the
// existing automatic selection (fenced to the exact provider MBID) and prepares
// the embedding PNG. It never requests the gallery or changes gallery gates.
func (service *ProviderArtwork) SelectEditionDefaults(ctx context.Context, releaseMBID string) error {
	if service == nil || service.acquisition == nil {
		return nil
	}
	mbid, err := artworkReleaseID(releaseMBID)
	if err != nil {
		return err
	}
	reader, ok := service.store.(providerArtworkEditionReleaseReader)
	if !ok {
		return nil
	}
	releaseIDs, err := reader.ReadLibraryReleaseIDsForMusicBrainzRelease(ctx, mbid)
	if err != nil {
		return fmt.Errorf("read edition local releases: %w", err)
	}
	problems := make([]error, 0)
	for _, releaseID := range releaseIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Re-check the binding before doing local work. Acquisition itself fences
		// any provider write, so a concurrent relink cannot persist stale artwork.
		current, linked, err := service.store.ReadReleaseMusicBrainzReleaseID(ctx, releaseID)
		if err != nil {
			problems = append(problems, fmt.Errorf("read release %s edition binding: %w", releaseID, err))
			continue
		}
		if !linked || current != mbid {
			continue
		}
		cover, err := service.store.ReadReleaseCover(ctx, releaseID)
		if err != nil {
			problems = append(problems, fmt.Errorf("read release %s default cover: %w", releaseID, err))
			continue
		}
		if cover.Warning != nil && *cover.Warning == persistence.AutomaticFirstCoverProviderWarning {
			// A later background download belongs in the gallery, not in the
			// release's already chosen fallback without an explicit apply.
			continue
		}
		if err := service.acquisition.ensureForEdition(ctx, releaseID, mbid); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			problems = append(problems, fmt.Errorf("select default release %s cover: %w", releaseID, err))
			continue
		}
		if err := service.ensureSelectedCoverDerivative(ctx, releaseID); err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

func (service *ProviderArtwork) ensureSelectedCoverDerivative(ctx context.Context, releaseID uuid.UUID) error {
	if service.derivatives == nil {
		return nil
	}
	cover, err := service.store.ReadReleaseCover(ctx, releaseID)
	if err != nil {
		return fmt.Errorf("read selected release cover for preparation: %w", err)
	}
	if cover.SelectedGeneration == nil || len(cover.SelectedBytes) == 0 {
		return nil
	}
	if err := ensurePublicationCoverDerivative(ctx, service.derivatives, cover.SelectedBytes); err != nil {
		return fmt.Errorf("prepare selected release cover derivative: %w", err)
	}
	return nil
}

// ListImages implements the editor's archive interface using local data only.
func (service *ProviderArtwork) ListImages(ctx context.Context, mbid string) ([]coverart.Image, error) {
	state, err := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil {
		return nil, err
	}
	result := make([]coverart.Image, 0, len(state.Images))
	frontListed := false
	for _, entry := range state.Images {
		if entry.Cached {
			frontListed = frontListed || state.FrontImageID != nil && entry.ID == *state.FrontImageID
			result = append(result, coverart.Image{
				ID: entry.ID, Front: entry.Front, Back: entry.Back, Types: entry.Types, Comment: entry.Comment,
				ThumbnailURL: "/api/library/provider-artwork/releases/" + state.ReleaseMBID + "/images/" + entry.ID,
			})
		}
	}
	if state.FrontStatus == persistence.CoverArtArchiveFrontPresent && !frontListed {
		// The exact front can be cached independently of a gallery listing,
		// including a standalone Apple Music original.
		result = append([]coverart.Image{{
			ID: cachedProviderFrontCandidateID, Front: true, Types: []string{"Front"},
			ThumbnailURL: "/api/library/provider-artwork/releases/" + state.ReleaseMBID + "/front",
		}}, result...)
	}
	if len(result) == 0 && state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete {
		eligible, err := service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
		if err != nil {
			return nil, err
		}
		if eligible {
			return nil, ErrProviderArtworkPending
		}
	}
	return result, nil
}

func (service *ProviderArtwork) DownloadFront(ctx context.Context, mbid string, destination io.Writer) (coverart.Result, error) {
	front, err := service.store.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil {
		return coverart.Result{}, err
	}
	if !front.Checked {
		return coverart.Result{}, ErrProviderArtworkPending
	}
	return writeCachedArtwork(destination, front.Data, front.MIME, front.SHA256)
}

func (service *ProviderArtwork) DownloadImage(ctx context.Context, mbid, id string, destination io.Writer) (coverart.Result, error) {
	if id == cachedProviderFrontCandidateID {
		return service.DownloadFront(ctx, mbid, destination)
	}
	image, err := service.store.ReadCoverArtArchiveImage(ctx, mbid, id)
	if err != nil {
		if errors.Is(err, persistence.ErrCoverArtArchiveImageNotFound) {
			return coverart.Result{}, nil
		}
		return coverart.Result{}, err
	}
	if !image.Listed {
		return coverart.Result{}, nil
	}
	return writeCachedArtwork(destination, image.Data, image.MIME, image.SHA256)
}

// Thumbnail serves a bounded local derivative without requesting upstream.
func (service *ProviderArtwork) Thumbnail(ctx context.Context, mbid, imageID string) (ReleaseCoverImage, error) {
	ctx, cancel := context.WithTimeout(ctx, releaseCoverThumbnailTimeout)
	defer cancel()
	select {
	case service.previews <- struct{}{}:
		defer func() { <-service.previews }()
	case <-ctx.Done():
		return ReleaseCoverImage{}, ctx.Err()
	}
	var data []byte
	if imageID == "" {
		front, err := service.store.ReadCoverArtArchiveFront(ctx, mbid)
		if err != nil {
			return ReleaseCoverImage{}, err
		}
		data = front.Data
	} else {
		image, err := service.store.ReadCoverArtArchiveImage(ctx, mbid, imageID)
		if err != nil {
			return ReleaseCoverImage{}, err
		}
		if image.Listed {
			data = image.Data
		}
	}
	if len(data) == 0 {
		return ReleaseCoverImage{}, persistence.ErrCoverArtArchiveImageNotFound
	}
	return releaseCoverThumbnail(ctx, data)
}

func (service *ProviderArtwork) once(ctx context.Context, key string, run func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	service.mu.Lock()
	if existing := service.flights[key]; existing != nil {
		service.mu.Unlock()
		select {
		case <-existing.done:
			return existing.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	flight := &providerArtworkFlight{done: make(chan struct{})}
	service.flights[key] = flight
	service.mu.Unlock()
	flight.err = run()
	service.mu.Lock()
	delete(service.flights, key)
	close(flight.done)
	service.mu.Unlock()
	return flight.err
}

func (service *ProviderArtwork) takeTransfer(ctx context.Context) error {
	select {
	case service.transfers <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (service *ProviderArtwork) downloadFront(ctx context.Context, mbid string, destination io.Writer, reuse func(context.Context, string, string) (bool, error)) (coverart.Result, error) {
	options := service.artworkOptions(mbid)
	options.Reuse = reuse
	if client, ok := service.client.(providerArtworkOptionsClient); ok {
		if options.ReserveOriginal == nil {
			return client.DownloadFrontWithOptions(ctx, mbid, destination, options)
		}
		return service.downloadBudgetedFront(ctx, mbid, destination, options, client)
	}
	if options.ReserveOriginal != nil {
		return coverart.Result{}, errArtworkOriginalBudgetUnavailable
	}
	return service.client.DownloadFrontWithCache(ctx, mbid, destination, reuse)
}

func (service *ProviderArtwork) downloadBudgetedFront(ctx context.Context, mbid string, destination io.Writer, options coverart.Options, client providerArtworkOptionsClient) (coverart.Result, error) {
	var provenID, provenMIME string
	reuse, reserve := options.Reuse, options.ReserveOriginal
	options.Reuse = func(ctx context.Context, id, mime string) (bool, error) {
		provenID, provenMIME = id, mime
		return reuse(ctx, id, mime)
	}
	var deniedWithProof bool
	options.ReserveOriginal = func(ctx context.Context, id string) (coverart.OriginalRequest, error) {
		request, err := reserve(ctx, id)
		// The client uses an empty admission key if a later redirect
		// invalidated the canonical proof, or a new attempt has started.
		deniedWithProof = id != "" && id == provenID && artworkOriginalAdmissionDenied(err)
		return request, err
	}
	result, err := service.checkArtworkOriginalReservation(client.DownloadFrontWithOptions(ctx, mbid, destination, options))
	if err != nil && ctx.Err() == nil && result.OriginalRequest == nil && deniedWithProof {
		// The earlier cache probe can have raced a competing commit. Reuse
		// only the same numbered image and MIME that this attempt proved.
		reused, readErr := reuse(ctx, provenID, provenMIME)
		if readErr != nil {
			return result, errors.Join(err, readErr)
		}
		if reused {
			return coverart.Result{Found: true, OriginalID: provenID, MIME: provenMIME, Reused: true}, nil
		}
	}
	return result, err
}

func (service *ProviderArtwork) downloadImage(ctx context.Context, mbid, imageID string, destination io.Writer) (coverart.Result, error) {
	options := service.artworkOptions(mbid)
	if client, ok := service.client.(providerArtworkOptionsClient); ok {
		return service.checkArtworkOriginalReservation(client.DownloadImageWithOptions(ctx, mbid, imageID, destination, options))
	}
	if options.ReserveOriginal != nil {
		return coverart.Result{}, errArtworkOriginalBudgetUnavailable
	}
	return service.client.DownloadImage(ctx, mbid, imageID, destination)
}

func (service *ProviderArtwork) artworkOptions(mbid string) coverart.Options {
	options := coverart.Options{}
	if service.originals != nil {
		options.ReserveOriginal = service.reserveArtworkOriginal(mbid)
	}
	store, ok := service.store.(providerArtworkResumeStore)
	if !ok {
		return options
	}
	options.Resume = coverart.ResumeHooks{
		Load: func(ctx context.Context, imageID, mime string) (coverart.Resume, bool, error) {
			resume, found, err := store.ReadCoverArtArchiveResume(ctx, mbid, imageID, mime)
			if err != nil || !found {
				return coverart.Resume{}, found, err
			}
			return coverart.Resume{
				ImageID: resume.ImageID, MIME: resume.MIME, ETag: resume.ETag,
				Total: resume.TotalSizeBytes, Data: resume.Data,
			}, true, nil
		},
		Discard: func(ctx context.Context, imageID, _ string) error {
			return store.DeleteCoverArtArchiveResume(ctx, mbid, imageID)
		},
	}
	return options
}

// finishArtworkDownloadFailure settles the request, atomically storing a
// usable prefix when one belongs to the exact live claim.
func (service *ProviderArtwork) finishArtworkDownloadFailure(ctx context.Context, mbid string, data []byte, result coverart.Result, invalidOriginal bool) error {
	if result.OriginalID == "" || result.MIME == "" || errors.Is(context.Cause(ctx), errArtworkOriginalWorkTimeout) {
		return finishArtworkOriginal(ctx, result, false)
	}
	if invalidOriginal {
		// A deterministic encoding failure invalidates every earlier prefix.
		return errors.Join(service.deleteArtworkResume(ctx, mbid, result.OriginalID), finishArtworkOriginal(ctx, result, false))
	}
	if result.Total <= 0 || result.ETag == "" || len(data) == 0 {
		// No usable new checkpoint. Keep any older one: changed representations
		// and malformed 206 responses are discarded by the client.
		return finishArtworkOriginal(ctx, result, false)
	}
	if int64(len(data)) >= result.Total || int64(len(data)) > releaseCoverCandidateMaxBytes ||
		result.Total > releaseCoverCandidateMaxBytes {
		// Full or oversized bytes without deterministic validation do not prove a
		// resumable prefix; keep the older checkpoint.
		return finishArtworkOriginal(ctx, result, false)
	}
	prefix := persistence.CoverArtArchiveResume{
		ImageID: result.OriginalID, MIME: result.MIME, ETag: result.ETag,
		TotalSizeBytes: result.Total, Data: data,
	}
	if result.OriginalRequest != nil {
		request, ok := result.OriginalRequest.(*artworkOriginalRequest)
		if !ok {
			return errArtworkOriginalBudgetUnavailable
		}
		if request.originalID != prefix.ImageID || request.releaseID.String() != mbid {
			return finishArtworkOriginal(ctx, result, false)
		}
		saveCtx, cancel := resumeStoreContext(ctx)
		defer cancel()
		if err := request.finishWithPrefix(saveCtx, prefix); err != nil {
			// A timeout or connection loss does not tell us whether the joint
			// settlement committed. Leave any still-live claim to expiry.
			return fmt.Errorf("finish cover art original request with prefix: %w", err)
		}
		return nil
	}
	if service.originals != nil {
		return errArtworkOriginalBudgetUnavailable
	}
	// Legacy narrow clients and stores have no production admission callback.
	if store, ok := service.store.(providerArtworkResumeStore); ok {
		saveCtx, cancel := resumeStoreContext(ctx)
		defer cancel()
		if err := store.SaveCoverArtArchiveResume(saveCtx, mbid, prefix); err != nil {
			return fmt.Errorf("preserve cover art archive resume: %w", err)
		}
	}
	return nil
}

func (service *ProviderArtwork) deleteArtworkResume(ctx context.Context, mbid, imageID string) error {
	store, ok := service.store.(providerArtworkResumeStore)
	if !ok || imageID == "" {
		return nil
	}
	deleteCtx, cancel := resumeStoreContext(ctx)
	defer cancel()
	if err := store.DeleteCoverArtArchiveResume(deleteCtx, mbid, imageID); err != nil {
		return fmt.Errorf("discard cover art archive resume: %w", err)
	}
	return nil
}

func (service *ProviderArtwork) discardArtworkResume(ctx context.Context, mbid, imageID string) {
	_ = service.deleteArtworkResume(ctx, mbid, imageID)
}

func (service *ProviderArtwork) cleanupArtworkResumes(ctx context.Context) {
	store, ok := service.store.(providerArtworkResumeStore)
	if !ok {
		return
	}
	service.mu.Lock()
	if !service.resumeCleanupAt.IsZero() && time.Since(service.resumeCleanupAt) < artworkResumeCleanupInterval {
		service.mu.Unlock()
		return
	}
	service.resumeCleanupAt = time.Now()
	service.mu.Unlock()
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), artworkResumeSaveTimeout)
	defer cancel()
	_ = store.DeleteExpiredCoverArtArchiveResumes(cleanupCtx, time.Now().Add(-persistence.CoverArtArchiveResumeTTL))
}

func resumeStoreContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// Detach unconditionally so a shutdown racing the save cannot discard the
	// bytes already received; the bounded timeout keeps the write finite.
	return context.WithTimeout(context.WithoutCancel(ctx), artworkResumeSaveTimeout)
}

func (service *ProviderArtwork) download(ctx context.Context, fetch func(io.Writer) (coverart.Result, error)) ([]byte, coverart.Result, error) {
	if err := service.takeTransfer(ctx); err != nil {
		return nil, coverart.Result{}, err
	}
	defer func() { <-service.transfers }()
	if err := ctx.Err(); err != nil {
		return nil, coverart.Result{}, err
	}
	var buffer bytes.Buffer
	result, err := fetch(&releaseCoverCandidateWriter{writer: &buffer, remaining: releaseCoverCandidateMaxBytes})
	data := buffer.Bytes()
	if err == nil {
		err = ctx.Err()
	}
	if err != nil || !result.Found || result.Reused {
		return data, result, err
	}
	format, _, _, err := artwork.Inspect(data)
	oversized := errors.Is(err, artwork.ErrDimensionsExceeded)
	if oversized {
		// Keep the original in the provider cache, but do not decode or
		// select it for publication above the existing input size limit.
		format = strings.TrimPrefix(result.MIME, "image/")
	}
	if err != nil && !oversized || result.MIME != "image/"+format || result.Size != int64(len(data)) ||
		(format != "png" && format != "jpeg") {
		return data, result, fmt.Errorf("%w: invalid image data", errProviderArtworkInvalidOriginal)
	}
	if err := artwork.ValidateEncoding(data, format); err != nil {
		return data, result, fmt.Errorf("%w: validate provider artwork original: %w", errProviderArtworkInvalidOriginal, err)
	}
	if !oversized {
		// The header/envelope alone does not distinguish a truncated JPEG or
		// corrupt compressed PNG from a usable original.
		if _, err := releaseCoverThumbnail(ctx, data); err != nil {
			if ctx.Err() != nil {
				return data, result, ctx.Err()
			}
			return data, result, fmt.Errorf("%w: decode provider artwork original: %w", errProviderArtworkInvalidOriginal, err)
		}
	}
	return data, result, nil
}

func writeCachedArtwork(destination io.Writer, data []byte, mime *string, sha []byte) (coverart.Result, error) {
	if len(data) == 0 || mime == nil {
		return coverart.Result{}, nil
	}
	count, err := io.Copy(destination, bytes.NewReader(data))
	if err != nil {
		return coverart.Result{}, err
	}
	return coverart.Result{Found: true, MIME: *mime, Size: count, SHA256: hex.EncodeToString(sha)}, nil
}

func artworkReleaseID(mbid string) (string, error) {
	if exact, ok := exactReleaseMBID(mbid); ok {
		return exact, nil
	}
	return "", ErrReleaseCoverInvalid
}
