package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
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
// fully assembled original. Unlike a cancelled decode, it can invalidate the
// checkpoint the attempt actually loaded.
var errProviderArtworkInvalidOriginal = errors.New("provider artwork original is invalid")

type providerArtworkStore interface {
	ReadCoverArtArchiveRelease(context.Context, string) (persistence.CoverArtArchiveRelease, error)
	ReadCoverArtArchiveFront(context.Context, string) (persistence.CoverArtArchiveFront, error)
	ReadCoverArtArchiveImage(context.Context, string, string) (persistence.CoverArtArchiveImage, error)
	SaveCoverArtArchiveFront(context.Context, string, string, []byte, string) error
	LinkCoverArtArchiveFront(context.Context, string, string, string) error
	MarkCoverArtArchiveFrontAbsent(context.Context, string, []string) error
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
	ListImages(context.Context, string) ([]coverart.Image, error)
	DownloadFrontWithOptions(context.Context, string, io.Writer, coverart.Options) (coverart.Result, error)
	DownloadImageWithOptions(context.Context, string, string, io.Writer, coverart.Options) (coverart.Result, error)
}

// providerArtworkResumeStore is optional so existing narrow store fixtures do
// not need to implement durable progress.
type providerArtworkResumeStore interface {
	ReadCoverArtArchiveResume(context.Context, string, string, string) (persistence.CoverArtArchiveResume, bool, error)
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
	mode domain.CatalogMode
	done chan struct{}
	err  error
}

// ProviderArtwork downloads and caches artwork by exact MusicBrainz edition.
// Its reader methods never talk to the network or select publication covers.
type ProviderArtwork struct {
	store       providerArtworkStore
	originals   providerArtworkOriginalStore
	client      providerArtworkClient
	archive     coverart.Provider
	acquisition *ReleaseCoverAcquisition
	editions    releaseArtworkRequester
	derivatives publicationCoverDerivativeEnsurer
	releaseURLs releaseArtworkURLReader
	appleMusic  domain.CoverProvider[domain.ImageData]
	policy      imagePolicyReader
	findApple   func(context.Context, string, domain.CatalogMode) ([]domain.Cover, error)
	findArchive func(context.Context, string, domain.CatalogMode) ([]domain.Cover, error)
	transfers   chan struct{}
	previews    chan struct{}
	mu          sync.Mutex
	flights     map[string]*providerArtworkFlight
	// resumeCleanupAt is guarded by mu and throttles expired-prefix cleanup.
	resumeCleanupAt time.Time
}

func NewProviderArtwork(repository *persistence.LibraryRepository, client *coverart.Client, editions *ReleaseArtworkScheduler) *ProviderArtwork {
	service := newProviderArtwork(repository, client)
	service.archive = coverart.Provider{Client: client}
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
	return service.ensureFront(ctx, mbid, domain.Default, nil)
}

// EditionArtworkFrontAttempts carries proof only from the front phase of one
// edition artwork delivery. It is not a cache or a durable resume checkpoint.
type EditionArtworkFrontAttempts struct {
	originals []coverart.CanonicalOriginal
	previous  string
}

func originalFingerprint(original coverart.CanonicalOriginal) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(original.ReleaseMBID+"\x00"+original.ID+"\x00"+original.MIME)))
}

// EnsureEditionFront returns the body attempts made by this delivery's front
// phase. Waiters on another delivery's front receive no witness.
func (service *ProviderArtwork) EnsureEditionFront(ctx context.Context, mbid string) (EditionArtworkFrontAttempts, error) {
	var attempts EditionArtworkFrontAttempts
	_, attempts.previous = persistence.MediaArchiveResult(ctx)
	err := service.ensureFront(ctx, mbid, domain.Default, func(original coverart.CanonicalOriginal) {
		attempts.originals = append(attempts.originals, original)
	})
	return attempts, err
}

func (service *ProviderArtwork) RefreshFront(ctx context.Context, mbid string) error {
	return service.ensureFront(ctx, mbid, domain.ForceRefresh, nil)
}

func (service *ProviderArtwork) ensureFront(ctx context.Context, mbid string, mode domain.CatalogMode, observe func(coverart.CanonicalOriginal)) error {
	mbid, err := artworkReleaseID(mbid)
	if err != nil {
		return err
	}
	service.cleanupArtworkResumes(ctx)
	refresh := mode == domain.ForceRefresh
	key := "front:" + mbid
	if id := persistence.MediaDeliveryID(ctx); id != 0 {
		key += fmt.Sprintf(":%d", id)
	}
	return service.once(ctx, key, mode, func() error {
		state, err := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
		hadFront := state.FrontStatus == persistence.CoverArtArchiveFrontPresent
		if err != nil || !refresh && hadFront {
			return err
		}
		order, err := service.coverOrder(ctx)
		if err != nil || len(order) == 0 || !refresh && !shouldCheckProviderFront(state, order, time.Now()) {
			return err
		}
		ctx, err := state.WithFrontGuard(ctx, order, refresh)
		if err != nil {
			return err
		}
		if err := persistence.MediaPolicy(ctx, order); err != nil {
			return err
		}
		var unresolved error
		for _, code := range order {
			if err := ctx.Err(); err != nil {
				return err
			}
			var found bool
			var lookupErr error
			switch code {
			case "apple_music":
				found, lookupErr, err = service.ensureAppleMusicFront(ctx, mbid, mode)
			case "caa":
				previous, _ := persistence.MediaArchiveResult(ctx)
				switch previous {
				case "absent":
					continue
				case "unresolved":
					lookupErr = errors.New("prior archive front check failed")
				default:
					var witness string
					found, lookupErr, err = service.ensureArchiveFront(ctx, mbid, hadFront, func(original coverart.CanonicalOriginal) {
						witness = originalFingerprint(original)
						if observe != nil {
							observe(original)
						}
					})
					if !found && err == nil {
						err = persistence.RecordMediaArchive(ctx, lookupErr != nil, witness)
					}
				}
			default:
				return errors.New("unknown cover provider")
			}
			unresolved = errors.Join(unresolved, lookupErr)
			if err != nil || found {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if unresolved != nil {
			return errors.Join(unresolved, service.store.RecordCoverArtArchiveFrontError(ctx, mbid, "provider front artwork check failed"))
		}
		return service.store.MarkCoverArtArchiveFrontAbsent(ctx, mbid, order)
	})
}

func (service *ProviderArtwork) ensureArchiveFront(ctx context.Context, mbid string, hadFront bool, observe func(coverart.CanonicalOriginal)) (found bool, unresolved, writeErr error) {
	ctx, cancel := artworkOriginalWorkContext(ctx)
	defer cancel()
	data, result, err := service.download(ctx, func(destination io.Writer) (coverart.Result, error) {
		reuse := func(ctx context.Context, imageID, mime string) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			err := service.store.LinkCoverArtArchiveFront(ctx, mbid, imageID, mime)
			if errors.Is(err, persistence.ErrCoverArtArchiveImageNotFound) {
				return false, nil
			}
			return err == nil, err
		}
		return service.downloadFront(ctx, mbid, destination, reuse, observe)
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if !hadFront && ctx.Err() == nil && result.OriginalRequest == nil && artworkOriginalAdmissionDenied(err) {
			// Another worker can commit the front between our initial read
			// and admission, even before a redirect proves a numbered image.
			current, readErr := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
			if readErr != nil {
				return false, nil, fmt.Errorf("reread cover art front cache after admission denial: %w", readErr)
			}
			if current.FrontStatus == persistence.CoverArtArchiveFrontPresent {
				return true, nil, nil
			}
		}
		if errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) ||
			errors.Is(err, persistence.ErrCoverArtOriginalRequestNotDue) {
			return false, nil, err
		}
		if errors.Is(err, errArtworkOriginalNotApplied) || errors.Is(err, persistence.ErrCoverFrontStale) {
			return false, nil, err
		}
		finishErr := service.finishArtworkDownloadFailure(ctx, mbid, data, result, errors.Is(err, errProviderArtworkInvalidOriginal), err)
		if finishErr != nil || ctx.Err() != nil {
			return false, nil, errors.Join(err, finishErr)
		}
		return false, err, nil
	}
	if !result.Found || result.Reused {
		// A negative result or cache reuse doesn't authorize changing any
		// checkpoint. Settle only a debit if one is still attached.
		if err := service.finishArtworkDownloadFailure(ctx, mbid, nil, coverart.Result{OriginalRequest: result.OriginalRequest}, false, nil); err != nil {
			return false, nil, err
		}
		return result.Reused, nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, nil, errors.Join(err, service.finishArtworkDownloadFailure(ctx, mbid, nil, result, false, err))
	}
	return true, nil, service.commitArtworkDownload(ctx, mbid, "", data, result)
}

func shouldCheckProviderFront(state persistence.CoverArtArchiveRelease, order []string, now time.Time) bool {
	switch state.FrontStatus {
	case persistence.CoverArtArchiveUnchecked:
		return true
	case persistence.CoverArtArchiveFrontAbsent:
		for _, code := range order {
			if !slices.Contains(state.FrontAbsenceProviders, code) {
				return true
			}
		}
		return len(state.FrontAbsenceProviders) == 0 || state.FrontError != nil ||
			state.FrontCheckedAt == nil || !now.Before(state.FrontCheckedAt.Add(persistence.CoverArtArchiveFrontAbsentTTL))
	default:
		return false
	}
}

// EnsureGallery caches originals only for source-linked editions. Successfully
// downloaded images survive a failed or interrupted gallery attempt.
func (service *ProviderArtwork) EnsureGallery(ctx context.Context, mbid string) error {
	return service.EnsureEditionGallery(ctx, mbid, EditionArtworkFrontAttempts{})
}

// EnsureEditionGallery defers originals already attempted by the front phase
// of this delivery, but continues to download other gallery originals.
func (service *ProviderArtwork) EnsureEditionGallery(ctx context.Context, mbid string, attempts EditionArtworkFrontAttempts) error {
	if enabled, err := service.archiveEnabled(ctx); err != nil || !enabled {
		return err
	}
	mbid, err := artworkReleaseID(mbid)
	if err != nil {
		return err
	}
	service.cleanupArtworkResumes(ctx)
	return service.once(ctx, "gallery:"+mbid, domain.Default, func() error {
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
		return service.downloadGallery(ctx, mbid, attempts)
	})
}

func (service *ProviderArtwork) downloadGallery(ctx context.Context, mbid string, attempts EditionArtworkFrontAttempts) (failure error) {
	var deferred persistence.CoverArtOriginalRequestBusyError
	var deferredOriginal bool
	defer func() {
		if failure != nil && ctx.Err() == nil && !errors.Is(failure, errArtworkOriginalNotApplied) {
			failure = errors.Join(failure, service.store.RecordCoverArtArchiveGalleryError(ctx, mbid, "Cover Art Archive gallery download failed"))
		}
		if !deferred.ExpiresAt.IsZero() {
			failure = errors.Join(failure, deferred)
		}
		if deferredOriginal {
			if failure == nil {
				failure = coverart.ErrOriginalDeferred
				return
			}
			failure = errors.Join(failure, coverart.ErrOriginalDeferred)
		}
	}()
	candidates, err := service.listGalleryCandidates(ctx, mbid)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	eligible, err := service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
	if err != nil || !eligible {
		return err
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
			return service.downloadImage(ctx, mbid, entry.ID, destination, attempts)
		})
		if errors.Is(err, coverart.ErrOriginalDeferred) {
			deferredOriginal = true
			continue
		}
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
					return fmt.Errorf("reread cover art gallery cache after admission denial: %w", readErr)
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
			if errors.Is(err, errArtworkOriginalNotApplied) {
				return err
			}
			finishErr := service.finishArtworkDownloadFailure(ctx, mbid, data, result, errors.Is(err, errProviderArtworkInvalidOriginal), err)
			if errors.Is(finishErr, errArtworkOriginalNotApplied) {
				return errors.Join(err, finishErr)
			}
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
			return errors.Join(err, service.finishArtworkDownloadFailure(ctx, mbid, nil, result, false, nil))
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(err, service.finishArtworkDownloadFailure(ctx, mbid, nil, result, false, err))
		}
		if err := service.commitArtworkDownload(ctx, mbid, entry.ID, data, result); err != nil {
			return err
		}
	}
	if firstFailure != nil || deferredOriginal || !deferred.ExpiresAt.IsZero() {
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

func (service *ProviderArtwork) listGalleryCandidates(ctx context.Context, mbid string) ([]persistence.CoverArtArchiveImage, error) {
	if err := service.takeTransfer(ctx); err != nil {
		return nil, err
	}
	list, err := service.FindCovers(ctx, "caa", mbid, domain.Default)
	<-service.transfers
	if err != nil {
		return nil, fmt.Errorf("read provider artwork gallery: %w", err)
	}
	candidates := make([]persistence.CoverArtArchiveImage, 0, len(list))
	for _, entry := range list {
		candidates = append(candidates, persistence.CoverArtArchiveImage{
			ID: entry.ID, Front: entry.Front, Back: entry.Back, Types: entry.Types, Comment: entry.Comment,
		})
	}
	return candidates, ctx.Err()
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
		order, err := service.coverOrder(bounded)
		if err != nil {
			return err
		}
		if len(order) > 0 && shouldCheckProviderFront(state, order, time.Now()) {
			cover, err := service.store.ReadReleaseCover(bounded, releaseID)
			if err != nil {
				return err
			}
			if service.editions != nil {
				if err := service.editions.RequestEdition(bounded, mbid); err != nil {
					return fmt.Errorf("request release artwork: %w", err)
				}
			} else if cover.FallbackEdition != mbid {
				return errors.New("release artwork scheduler is unavailable")
			}
			if cover.FallbackEdition != mbid {
				return ErrProviderArtworkPending
			}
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
			// A later front is available for explicit application. It does not
			// revoke a committed coverless selection for this exact edition.
			if cover.FallbackEdition != mbid && state.FrontStatus == persistence.CoverArtArchiveFrontPresent {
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
	order, err := service.coverOrder(ctx)
	if err != nil || len(order) == 0 {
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
		enabled, err := service.archiveEnabled(ctx)
		if err != nil {
			return nil, err
		}
		if !enabled {
			return result, nil
		}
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

func (service *ProviderArtwork) once(ctx context.Context, key string, mode domain.CatalogMode, run func() error) error {
	var flight *providerArtworkFlight
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		service.mu.Lock()
		existing := service.flights[key]
		if existing == nil {
			flight = &providerArtworkFlight{mode: mode, done: make(chan struct{})}
			service.flights[key] = flight
			service.mu.Unlock()
			break
		}
		service.mu.Unlock()
		select {
		case <-existing.done:
			if existing.mode != mode {
				continue
			}
			// Only a standalone deferral is local to the other delivery.
			// A joined failure must not replay failing originals for waiters.
			if existing.err != coverart.ErrOriginalDeferred {
				return existing.err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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

func (service *ProviderArtwork) downloadFront(
	ctx context.Context,
	mbid string,
	destination io.Writer,
	reuse func(context.Context, string, string) (bool, error),
	observe func(coverart.CanonicalOriginal),
) (coverart.Result, error) {
	options := service.artworkOptions(mbid)
	options.Reuse = reuse
	options.ObserveOriginalAttempt = observe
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
			return result, fmt.Errorf("reread proven cover art front after admission denial: %w", readErr)
		}
		if reused {
			return coverart.Result{Found: true, OriginalID: provenID, MIME: provenMIME, Reused: true}, nil
		}
	}
	return result, err
}

func (service *ProviderArtwork) downloadImage(
	ctx context.Context,
	mbid, imageID string,
	destination io.Writer,
	attempts EditionArtworkFrontAttempts,
) (coverart.Result, error) {
	options := service.galleryArtworkOptions(mbid, attempts)
	if client, ok := service.client.(providerArtworkOptionsClient); ok {
		return service.checkArtworkOriginalReservation(downloadArchiveCover(ctx, client, mbid, imageID, destination, options))
	}
	if options.ReserveOriginal != nil {
		return coverart.Result{}, errArtworkOriginalBudgetUnavailable
	}
	return service.client.DownloadImage(ctx, mbid, imageID, destination)
}

func (service *ProviderArtwork) galleryArtworkOptions(mbid string, attempts EditionArtworkFrontAttempts) coverart.Options {
	options := service.artworkOptions(mbid)
	if len(attempts.originals) != 0 || attempts.previous != "" {
		options.DeferOriginal = func(original coverart.CanonicalOriginal) bool {
			return slices.Contains(attempts.originals, original) || attempts.previous == originalFingerprint(original)
		}
	}
	return options
}

func (service *ProviderArtwork) artworkOptions(mbid string) coverart.Options {
	options := coverart.Options{}
	if service.originals != nil {
		options.ReserveOriginal = service.reserveArtworkOriginal(mbid, nil)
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
			var witness coverart.ResumeWitness
			if resume.Generation != uuid.Nil {
				witness = coverart.ResumeWitness{ImageID: resume.ImageID, MIME: resume.MIME, Generation: resume.Generation.String()}
			}
			return coverart.Resume{
				ImageID: resume.ImageID, MIME: resume.MIME, ETag: resume.ETag,
				Total: resume.TotalSizeBytes, Data: resume.Data, Witness: witness,
			}, true, nil
		},
	}
	return options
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
