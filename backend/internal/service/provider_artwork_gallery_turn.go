package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type providerArtworkGalleryTurnStore interface {
	ReadReleaseArtworkFrontPhase(context.Context, string, persistence.ReleaseArtworkExecution) (prepared, attempted bool, err error)
	MarkReleaseArtworkFrontAttempted(context.Context, string, persistence.ReleaseArtworkExecution, bool) error
	ReadReleaseArtworkTurn(context.Context, string, persistence.ReleaseArtworkExecution) (persistence.ReleaseArtworkTurn, error)
	InitializeReleaseArtworkGallery(context.Context, string, persistence.ReleaseArtworkExecution, []persistence.CoverArtArchiveImage) error
	CommitReleaseArtworkTurn(context.Context, string, persistence.ReleaseArtworkExecution, string) (persistence.ReleaseArtworkTurn, error)
	DeferReleaseArtworkListing(context.Context, string, persistence.ReleaseArtworkExecution, time.Duration) (persistence.ReleaseArtworkTurn, error)
}

var _ providerArtworkGalleryTurnStore = (*persistence.LibraryRepository)(nil)

var errArtworkGalleryTurnStoreUnavailable = errors.New("edition artwork gallery turn store is unavailable")

// ReadEditionArtworkFrontPhase checks this job's prior front/default
// preparation without choosing an image for its gallery turn.
func (service *ProviderArtwork) ReadEditionArtworkFrontPhase(
	ctx context.Context,
	mbid string,
	execution persistence.ReleaseArtworkExecution,
) (prepared, attempted bool, err error) {
	store, ok := service.store.(providerArtworkGalleryTurnStore)
	if !ok {
		return false, false, errArtworkGalleryTurnStoreUnavailable
	}
	return store.ReadReleaseArtworkFrontPhase(ctx, mbid, execution)
}

// MarkEditionArtworkFrontAttempted records whether front/default preparation
// succeeded, independently of gallery readiness.
func (service *ProviderArtwork) MarkEditionArtworkFrontAttempted(
	ctx context.Context,
	mbid string,
	execution persistence.ReleaseArtworkExecution,
	prepared bool,
) error {
	store, ok := service.store.(providerArtworkGalleryTurnStore)
	if !ok {
		return errArtworkGalleryTurnStoreUnavailable
	}
	return store.MarkReleaseArtworkFrontAttempted(ctx, mbid, execution, prepared)
}

// EditionArtworkGalleryContinuation asks the worker to yield its slot and
// resume the same delivery without spending an ordinary job retry.
// A zero WakeAt and WakeAfter means another original is already due.
type EditionArtworkGalleryContinuation struct {
	WakeAt    time.Time
	WakeAfter time.Duration
}

func (EditionArtworkGalleryContinuation) Error() string {
	return "edition artwork gallery needs another turn"
}

// EnsureEditionGalleryTurn initializes the durable candidate list, if needed,
// and dispatches at most one original body for this job execution.
func (service *ProviderArtwork) EnsureEditionGalleryTurn(
	ctx context.Context,
	mbid string,
	attempts EditionArtworkFrontAttempts,
	execution persistence.ReleaseArtworkExecution,
) error {
	mbid, err := artworkReleaseID(mbid)
	if err != nil {
		return err
	}
	store, ok := service.store.(providerArtworkGalleryTurnStore)
	if !ok {
		return errArtworkGalleryTurnStoreUnavailable
	}
	ctx, cancel := artworkOriginalWorkContext(ctx)
	defer cancel()
	service.cleanupArtworkResumes(ctx)
	eligible, err := service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
	if err != nil || !eligible {
		return err
	}
	turn, err := store.ReadReleaseArtworkTurn(ctx, mbid, execution)
	if err != nil {
		return err
	}
	if !turn.Listed && !turn.Done {
		if !turn.WakeAt.IsZero() || turn.WakeAfter > 0 {
			turn, err = store.CommitReleaseArtworkTurn(ctx, mbid, execution, "")
			if err != nil {
				return err
			}
			return galleryTurnContinuation(turn)
		}
		candidates, listErr := service.listGalleryCandidates(ctx, mbid)
		if listErr != nil {
			if retryAfter := artworkRetryAfter(listErr); retryAfter > 0 && ctx.Err() == nil {
				turn, err = store.DeferReleaseArtworkListing(ctx, mbid, execution, retryAfter)
				if err != nil {
					return err
				}
				return galleryTurnContinuation(turn)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.Join(listErr, service.store.RecordCoverArtArchiveGalleryError(ctx, mbid, "Cover Art Archive gallery listing failed"))
		}
		eligible, err = service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
		if err != nil || !eligible {
			return err
		}
		if err := store.InitializeReleaseArtworkGallery(ctx, mbid, execution, candidates); err != nil {
			return err
		}
		turn, err = store.ReadReleaseArtworkTurn(ctx, mbid, execution)
		if err != nil {
			return err
		}
	}
	var imageID string
	if turn.Image != nil && !turn.Done {
		imageID = turn.Image.ID
		selectedCtx := persistence.OnSelectedReleaseArtworkTurn(ctx, execution, imageID)
		if err := service.downloadGalleryTurnOriginal(selectedCtx, mbid, imageID, attempts); err != nil {
			return err
		}
	}
	turn, err = store.CommitReleaseArtworkTurn(ctx, mbid, execution, imageID)
	if err != nil {
		return err
	}
	return galleryTurnContinuation(turn)
}

func galleryTurnContinuation(turn persistence.ReleaseArtworkTurn) error {
	if turn.Done {
		return nil
	}
	return EditionArtworkGalleryContinuation{WakeAt: turn.WakeAt, WakeAfter: turn.WakeAfter}
}

func artworkRetryAfter(err error) time.Duration {
	if limited, ok := errors.AsType[*coverart.RateLimitError](err); ok && !limited.RetryAfter.IsZero() {
		return max(0, time.Until(limited.RetryAfter))
	}
	return 0
}

// Download errors with a confirmed outcome belong to the image's durable
// retry ledger, not the edition job. Unconfirmed writes use ordinary job
// error handling instead of asking the scheduler to continue as if applied.
func (service *ProviderArtwork) downloadGalleryTurnOriginal(ctx context.Context, mbid, imageID string, attempts EditionArtworkFrontAttempts) error {
	client, hasOptions := service.client.(providerArtworkOptionsClient)
	retryStore, hasRetryStore := service.originals.(providerArtworkOriginalRetryStore)
	if !hasOptions || !hasRetryStore {
		return errArtworkOriginalBudgetUnavailable
	}
	options := service.galleryArtworkOptions(mbid, attempts)
	options.YieldOnRangeRejection = true
	options.ReserveOriginal = service.reserveArtworkOriginal(mbid, retryStore)

	data, result, failure := service.download(ctx, func(destination io.Writer) (coverart.Result, error) {
		return service.checkArtworkOriginalReservation(client.DownloadImageWithOptions(ctx, mbid, imageID, destination, options))
	})
	if errors.Is(failure, persistence.ErrReleaseArtworkExecutionStale) {
		return failure
	}
	if failure == nil {
		failure = ctx.Err()
	}
	if failure == nil && !result.Found {
		failure = errors.New("listed artwork original is not available")
	}
	if failure == nil {
		eligible, err := service.store.CoverArtArchiveGalleryEligible(ctx, mbid)
		if err != nil || !eligible {
			return errors.Join(err, service.finishArtworkDownloadFailure(ctx, mbid, nil, result, false))
		}
		return service.commitArtworkDownload(ctx, mbid, imageID, data, result)
	}
	if result.OriginalRequest == nil {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case artworkOriginalAdmissionDenied(failure),
			errors.Is(failure, coverart.ErrOriginalDeferred),
			errors.Is(failure, coverart.ErrOriginalRestartRequired):
			// A racing cache commit, lease, retry deadline, an exhausted
			// budget or a same-delivery front witness consumes no new debit.
			// The range rejection has already been settled by the client.
			return nil
		default:
			return fmt.Errorf("download gallery image %s: %w", imageID, failure)
		}
	}
	if err := service.finishArtworkDownloadFailureWithRetry(ctx, mbid, data, result,
		errors.Is(failure, errProviderArtworkInvalidOriginal), artworkRetryAfter(failure)); err != nil {
		if errors.Is(err, persistence.ErrReleaseArtworkExecutionStale) {
			return err
		}
		return errors.Join(failure, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return service.store.RecordCoverArtArchiveImageError(ctx, mbid, imageID, "Cover Art Archive original download failed")
}
