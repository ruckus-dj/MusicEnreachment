package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var errArtworkOriginalBudgetUnavailable = errors.New("cover art original request budget is unavailable")

// Start the work deadline before any claim. Leave room inside the lease for
// bounded detached settlement and the existing short shutdown checkpoint.
const artworkOriginalWorkTimeout = persistence.CoverArtOriginalRequestLease - time.Minute

var errArtworkOriginalWorkTimeout = errors.New("cover art original work exceeded its lease safety margin")

func artworkOriginalWorkContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, artworkOriginalWorkTimeout, errArtworkOriginalWorkTimeout)
}

type providerArtworkOriginalStore interface {
	ReserveCoverArtOriginalRequest(context.Context, uuid.UUID, string, uuid.UUID) error
	FinishCoverArtOriginalRequest(context.Context, uuid.UUID, string, uuid.UUID, persistence.CoverArtOriginalRequestDisposition) error
}

type providerArtworkOriginalPrefixStore interface {
	FinishCoverArtOriginalRequestWithPrefix(context.Context, uuid.UUID, string, uuid.UUID, persistence.CoverArtArchiveResume) error
}

var _ providerArtworkOriginalPrefixStore = (*persistence.LibraryRepository)(nil)

type artworkOriginalRequest struct {
	store      providerArtworkOriginalStore
	releaseID  uuid.UUID
	originalID string
	token      uuid.UUID
	settleBy   time.Time
}

func (service *ProviderArtwork) reserveArtworkOriginal(mbid string) func(context.Context, string) (coverart.OriginalRequest, error) {
	releaseID, parseErr := uuid.Parse(mbid)
	return func(ctx context.Context, originalID string) (coverart.OriginalRequest, error) {
		if parseErr != nil {
			return nil, fmt.Errorf("reserve cover art original request: %w", parseErr)
		}
		request := &artworkOriginalRequest{
			store: service.originals, releaseID: releaseID, originalID: originalID, token: uuid.New(),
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

func (request *artworkOriginalRequest) finish(ctx context.Context, disposition persistence.CoverArtOriginalRequestDisposition) error {
	ctx, cancel := context.WithDeadline(ctx, request.settleBy)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return request.store.FinishCoverArtOriginalRequest(ctx, request.releaseID, request.originalID, request.token, disposition)
}

func (request *artworkOriginalRequest) finishWithPrefix(ctx context.Context, prefix persistence.CoverArtArchiveResume) error {
	store, ok := request.store.(providerArtworkOriginalPrefixStore)
	if !ok {
		return errArtworkOriginalBudgetUnavailable
	}
	ctx, cancel := context.WithDeadline(ctx, request.settleBy)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.FinishCoverArtOriginalRequestWithPrefix(ctx, request.releaseID, request.originalID, request.token, prefix)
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

func finishArtworkOriginal(ctx context.Context, result coverart.Result, committed bool) error {
	if result.OriginalRequest == nil {
		return nil
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if !committed {
		return result.OriginalRequest.Consume(finishCtx)
	}
	request, ok := result.OriginalRequest.(*artworkOriginalRequest)
	if !ok {
		return errArtworkOriginalBudgetUnavailable
	}
	if request.originalID != result.OriginalID {
		// A mismatched MIME can still yield a cacheable standalone front, but
		// the bytes no longer prove the numbered original that was claimed.
		return request.Consume(finishCtx)
	}
	// Cache first: the cache and ledger currently have separate transactions.
	// A crash or uncertain commit cannot refund an already dispatched request.
	// On the next delivery, a stored front or original wins over ledger denial.
	if err := request.finish(finishCtx, persistence.CoverArtOriginalRequestSucceeded); err != nil {
		return fmt.Errorf("complete cover art original request: %w", err)
	}
	return nil
}
