package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var errArtworkOriginalBudgetUnavailable = errors.New("cover art original request budget is unavailable")
var errArtworkOriginalNotApplied = errors.New("cover art original request settlement was not applied")

// Start the work deadline before any claim. Leave room inside the lease for
// bounded detached settlement and the existing short shutdown checkpoint.
const artworkOriginalWorkTimeout = persistence.CoverArtOriginalRequestLease - time.Minute
const artworkOriginalSettlementTimeout = 5 * time.Second

var errArtworkOriginalWorkTimeout = errors.New("cover art original work exceeded its lease safety margin")

func artworkOriginalWorkContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, artworkOriginalWorkTimeout, errArtworkOriginalWorkTimeout)
}

type providerArtworkOriginalStore interface {
	ReserveCoverArtOriginalRequest(context.Context, uuid.UUID, string, uuid.UUID) error
	FinishCoverArtOriginalRequest(context.Context, uuid.UUID, string, uuid.UUID, persistence.CoverArtOriginalRequestDisposition) error
	FinishCoverArtOriginalRequestFailure(context.Context, uuid.UUID, string, uuid.UUID, *persistence.CoverArtArchiveResumeWitness, bool, *persistence.CoverArtArchiveResume) (bool, error)
	SaveClaimedCoverArtArchiveFront(context.Context, uuid.UUID, string, uuid.UUID, []byte, string, *persistence.CoverArtArchiveResumeWitness) (bool, error)
	SaveClaimedCoverArtArchiveImageData(context.Context, uuid.UUID, string, uuid.UUID, []byte, string, *persistence.CoverArtArchiveResumeWitness) (bool, error)
	SaveClaimedUnprovenCoverArtArchiveFront(context.Context, uuid.UUID, string, uuid.UUID, []byte, string, *persistence.CoverArtArchiveResumeWitness) (bool, error)
	SaveClaimedUnprovenCoverArtArchiveImageData(context.Context, uuid.UUID, string, string, uuid.UUID, []byte, string, *persistence.CoverArtArchiveResumeWitness) (bool, error)
}

type providerArtworkOriginalRetryStore interface {
	FinishCoverArtOriginalRequestFailureWithRetry(context.Context, uuid.UUID, string, uuid.UUID, *persistence.CoverArtArchiveResumeWitness, bool, *persistence.CoverArtArchiveResume, time.Duration) (bool, error)
}

type providerArtworkOriginalObservationStore interface {
	FinishCoverArtOriginalRequestObservedFailure(context.Context, uuid.UUID, string, uuid.UUID, *persistence.CoverArtArchiveResumeWitness, bool, *persistence.CoverArtArchiveResume, *time.Duration, *persistence.CoverArtOriginalFailure) (bool, error)
}

var _ providerArtworkOriginalStore = (*persistence.LibraryRepository)(nil)
var _ providerArtworkOriginalRetryStore = (*persistence.LibraryRepository)(nil)
var _ providerArtworkOriginalObservationStore = (*persistence.LibraryRepository)(nil)
var _ coverart.OriginalRequestInvalidator = (*artworkOriginalRequest)(nil)

type artworkOriginalRequest struct {
	store      providerArtworkOriginalStore
	retryStore providerArtworkOriginalRetryStore
	releaseID  uuid.UUID
	originalID string
	token      uuid.UUID
	settleBy   time.Time
}

func (service *ProviderArtwork) reserveArtworkOriginal(mbid string, retryStore providerArtworkOriginalRetryStore) func(context.Context, string) (coverart.OriginalRequest, error) {
	releaseID, parseErr := uuid.Parse(mbid)
	return func(ctx context.Context, originalID string) (coverart.OriginalRequest, error) {
		if parseErr != nil {
			return nil, fmt.Errorf("reserve cover art original request: %w", parseErr)
		}
		request := &artworkOriginalRequest{
			store: service.originals, retryStore: retryStore, releaseID: releaseID, originalID: originalID, token: uuid.New(),
			// Conservative local lease bound, measured before the DB grants it.
			settleBy: time.Now().Add(persistence.CoverArtOriginalRequestLease),
		}
		if err := request.store.ReserveCoverArtOriginalRequest(ctx, request.releaseID, request.originalID, request.token); err != nil {
			// Even an ambiguous reservation cannot authorize dispatch. If the
			// transaction committed, the ledger retains the conservative charge.
			return nil, err
		}
		return request, nil
	}
}

func (request *artworkOriginalRequest) Refund(ctx context.Context) error {
	return request.finish(ctx, persistence.CoverArtOriginalRequestRedirect)
}

func (request *artworkOriginalRequest) Consume(ctx context.Context) error {
	return request.finish(ctx, persistence.CoverArtOriginalRequestConsumed)
}

func (request *artworkOriginalRequest) ConsumeWithInvalidation(ctx context.Context, loaded coverart.ResumeWitness) (bool, error) {
	return request.ConsumeRejectedRange(ctx, loaded, nil)
}

func (request *artworkOriginalRequest) ConsumeRejectedRange(ctx context.Context, loaded coverart.ResumeWitness, exchange *coverart.OriginalExchange) (bool, error) {
	witness, err := request.resumeWitness(loaded)
	if err != nil {
		return false, err
	}
	if witness == nil {
		return false, errArtworkOriginalNotApplied
	}
	failure := artworkOriginalFailure(exchange, coverart.ErrOriginalRestartRequired)
	applied, err := request.finishFailure(ctx, witness, true, nil, 0, failure)
	if err == nil && !applied {
		return false, errArtworkOriginalNotApplied
	}
	return applied, err
}

func (request *artworkOriginalRequest) resumeWitness(loaded coverart.ResumeWitness) (*persistence.CoverArtArchiveResumeWitness, error) {
	if loaded == (coverart.ResumeWitness{}) {
		return nil, nil
	}
	generation, err := uuid.Parse(loaded.Generation)
	if err != nil || generation == uuid.Nil || loaded.ImageID != request.originalID || loaded.ImageID == "" {
		return nil, errors.New("cover art checkpoint does not match claimed original")
	}
	return &persistence.CoverArtArchiveResumeWitness{ImageID: loaded.ImageID, MIME: loaded.MIME, Generation: generation}, nil
}

func (request *artworkOriginalRequest) finish(ctx context.Context, disposition persistence.CoverArtOriginalRequestDisposition) error {
	ctx, cancel := context.WithDeadline(ctx, request.settleBy)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return request.store.FinishCoverArtOriginalRequest(ctx, request.releaseID, request.originalID, request.token, disposition)
}

func (request *artworkOriginalRequest) finishFailure(ctx context.Context, observed *persistence.CoverArtArchiveResumeWitness, invalidate bool, prefix *persistence.CoverArtArchiveResume, retryAfter time.Duration, failure *persistence.CoverArtOriginalFailure) (bool, error) {
	ctx, cancel := context.WithDeadline(ctx, request.settleBy)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if store, ok := request.store.(providerArtworkOriginalObservationStore); ok {
		var hint *time.Duration
		if request.retryStore != nil {
			hint = &retryAfter
		}
		return store.FinishCoverArtOriginalRequestObservedFailure(ctx, request.releaseID, request.originalID, request.token, observed, invalidate, prefix, hint, failure)
	}
	if request.retryStore != nil {
		return request.retryStore.FinishCoverArtOriginalRequestFailureWithRetry(ctx, request.releaseID, request.originalID, request.token, observed, invalidate, prefix, retryAfter)
	}
	return request.store.FinishCoverArtOriginalRequestFailure(ctx, request.releaseID, request.originalID, request.token, observed, invalidate, prefix)
}

func artworkOriginalAdmissionDenied(err error) bool {
	return errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) ||
		errors.Is(err, persistence.ErrCoverArtOriginalRequestNotDue) ||
		errors.Is(err, persistence.ErrCoverArtOriginalRequestExhausted) ||
		errors.Is(err, persistence.ErrCoverArtOriginalRequestSucceeded)
}

func (service *ProviderArtwork) checkArtworkOriginalReservation(result coverart.Result, err error) (coverart.Result, error) {
	if err == nil && result.Found && !result.Reused && service.originals != nil && result.OriginalRequest == nil {
		return coverart.Result{}, errArtworkOriginalBudgetUnavailable
	}
	return result, err
}

// finishArtworkDownloadFailure never changes a checkpoint without the claim
// that received the response. Invalidation and verified new bytes are settled
// together, so neither can overwrite a superseding checkpoint.
func (service *ProviderArtwork) finishArtworkDownloadFailure(ctx context.Context, mbid string, data []byte, result coverart.Result, invalidOriginal bool, cause error) error {
	return service.finishArtworkDownloadFailureWithRetry(ctx, mbid, data, result, invalidOriginal, 0, cause)
}

func (service *ProviderArtwork) finishArtworkDownloadFailureWithRetry(ctx context.Context, mbid string, data []byte, result coverart.Result, invalidOriginal bool, retryAfter time.Duration, cause error) error {
	if result.OriginalRequest == nil {
		return nil
	}
	request, ok := result.OriginalRequest.(*artworkOriginalRequest)
	if !ok || request.releaseID.String() != mbid {
		return errArtworkOriginalBudgetUnavailable
	}
	observed, err := request.resumeWitness(result.Witness)
	if err != nil {
		return err
	}
	var prefix *persistence.CoverArtArchiveResume
	if !invalidOriginal && !errors.Is(context.Cause(ctx), errArtworkOriginalWorkTimeout) &&
		result.OriginalID != "" && result.OriginalID == request.originalID && result.MIME != "" &&
		result.ETag != "" && result.Total <= releaseCoverCandidateMaxBytes && len(data) > 0 && int64(len(data)) < result.Total {
		prefix = &persistence.CoverArtArchiveResume{
			ImageID: result.OriginalID, MIME: result.MIME, ETag: result.ETag, TotalSizeBytes: result.Total, Data: data,
		}
	}
	timeout := artworkOriginalSettlementTimeout
	if observed != nil || prefix != nil {
		timeout = artworkResumeSaveTimeout
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	failure := artworkOriginalFailure(result.OriginalExchange, cause)
	applied, err := request.finishFailure(saveCtx, observed, result.InvalidateResume || invalidOriginal, prefix, retryAfter, failure)
	if err != nil {
		// Don't settle a second time after an unconfirmed transaction.
		return fmt.Errorf("finish failed cover art original request: %w", err)
	}
	if !applied {
		return errArtworkOriginalNotApplied
	}
	return nil
}

func artworkOriginalFailure(exchange *coverart.OriginalExchange, cause error) *persistence.CoverArtOriginalFailure {
	if exchange == nil || cause == nil {
		return nil
	}
	facts := deliverydiagnostic.FactsOf(cause)
	reason, stage := facts.Reason, facts.Stage
	if reason == "" {
		switch {
		case errors.Is(cause, context.Canceled):
			reason = "cancelled"
		case facts.Action == deliverydiagnostic.ActionWriteCoverBody:
			reason = "write_error"
		case errors.Is(cause, context.DeadlineExceeded):
			reason = "deadline_exceeded"
		case exchange.HTTPStatus >= 400:
			reason = "http_status"
		default:
			reason = "invalid_response"
		}
	}
	if stage == "" && exchange.HTTPStatus != 0 {
		stage = deliverydiagnostic.StageProcessingResponse
		if reason == "http_status" {
			stage = deliverydiagnostic.StageHTTPRequest
		}
	}
	duration, basis := facts.DurationMS, facts.DurationBasis
	if duration == nil {
		duration = new(int(exchange.Elapsed.Milliseconds()))
		basis = deliverydiagnostic.DurationBasisHTTPExchange
	}
	return (persistence.CoverArtOriginalFailure{
		Reason: reason, Stage: string(stage), HTTPStatus: &exchange.HTTPStatus,
		DurationMS: duration, DurationBasis: string(basis),
	}).Safe()
}

func (service *ProviderArtwork) commitArtworkDownload(ctx context.Context, mbid, galleryID string, data []byte, result coverart.Result) error {
	front := galleryID == ""
	if result.OriginalRequest == nil {
		if service.originals != nil {
			return errArtworkOriginalBudgetUnavailable
		}
		if front {
			return service.store.SaveCoverArtArchiveFront(ctx, mbid, result.OriginalID, data, result.MIME)
		}
		return service.store.SaveCoverArtArchiveImageData(ctx, mbid, galleryID, data, result.MIME, result.OriginalID == galleryID)
	}
	request, ok := result.OriginalRequest.(*artworkOriginalRequest)
	if !ok || request.releaseID.String() != mbid || !front && request.originalID != galleryID {
		return errArtworkOriginalBudgetUnavailable
	}
	observed, err := request.resumeWitness(result.Witness)
	if err != nil {
		return err
	}
	commitCtx, cancel := context.WithDeadline(ctx, request.settleBy)
	defer cancel()
	var applied bool
	switch {
	case request.originalID != result.OriginalID:
		// Without canonical proof the bytes may be cached, but cannot succeed
		// the numbered claim. An unproven result only invalidates a checkpoint
		// it actually contradicted.
		if !result.InvalidateResume {
			observed = nil
		}
		if front {
			applied, err = request.store.SaveClaimedUnprovenCoverArtArchiveFront(commitCtx, request.releaseID, request.originalID, request.token, data, result.MIME, observed)
		} else {
			applied, err = request.store.SaveClaimedUnprovenCoverArtArchiveImageData(commitCtx, request.releaseID, request.originalID, galleryID, request.token, data, result.MIME, observed)
		}
	case front:
		applied, err = request.store.SaveClaimedCoverArtArchiveFront(commitCtx, request.releaseID, request.originalID, request.token, data, result.MIME, observed)
	default:
		applied, err = request.store.SaveClaimedCoverArtArchiveImageData(commitCtx, request.releaseID, request.originalID, request.token, data, result.MIME, observed)
	}
	if err == nil && applied {
		return ctx.Err()
	}
	if errors.Is(err, persistence.ErrReleaseArtworkExecutionStale) || errors.Is(err, persistence.ErrCoverFrontStale) {
		return err
	}
	// A rejected front claim did not write the observed version, even if
	// another provider saved identical bytes.
	if front && err == nil {
		return errArtworkOriginalNotApplied
	}
	// A connection error can hide a committed transaction. A stale gallery claim or
	// an immutable cache can also coexist with a matching stored result. Read
	// the authoritative cache once; don't retry the write, settle again, or
	// fetch any more bytes.
	match, readErr := service.matchesArtworkDownload(ctx, request, galleryID, data, result)
	if match {
		return ctx.Err()
	}
	if err == nil {
		err = errArtworkOriginalNotApplied
	}
	return errors.Join(ctx.Err(), fmt.Errorf("complete cover art original request: %w", err), readErr)
}

func (service *ProviderArtwork) matchesArtworkDownload(ctx context.Context, request *artworkOriginalRequest, galleryID string, data []byte, result coverart.Result) (bool, error) {
	readCtx, cancel := resumeStoreContext(ctx)
	defer cancel()
	digest := sha256.Sum256(data)
	if galleryID == "" {
		store, ok := service.store.(interface {
			ConfirmClaimedCoverArtArchiveFront(context.Context, uuid.UUID, string, uuid.UUID, string, []byte) (bool, error)
		})
		if !ok {
			return false, nil
		}
		return store.ConfirmClaimedCoverArtArchiveFront(readCtx, request.releaseID, request.originalID, request.token, result.MIME, digest[:])
	}
	image, err := service.store.ReadCoverArtArchiveImage(readCtx, request.releaseID.String(), galleryID)
	if errors.Is(err, persistence.ErrCoverArtArchiveImageNotFound) {
		return false, nil
	}
	return err == nil && image.Listed && image.Cached && image.MIME != nil && *image.MIME == result.MIME &&
		bytes.Equal(image.SHA256, digest[:]), err
}
