package service

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

func (service *ProviderFetchService) searchArtistsForDelivery(ctx context.Context, provider *musicbrainz.Provider, intent providerFetchIntent, fence persistence.ProviderDeliveryFence) (musicbrainz.SearchResult, error) {
	budget, err := service.cache.ReadMandatoryArtistSearchBudget(ctx, fence)
	if err != nil {
		if errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
			// A confirmed loss of matching authority is not a journal failure.
			return musicbrainz.SearchResult{}, err
		}
		return musicbrainz.SearchResult{}, service.snoozeUncertainArtistSearch(ctx, time.Time{})
	}
	if budget == nil {
		return provider.SearchArtists(ctx, intent.Query, intent.Offset, intent.Limit)
	}
	if budget.Attempts >= persistence.MandatoryArtistSearchMaxAttempts {
		return musicbrainz.SearchResult{}, persistence.ErrMandatoryArtistSearchExhausted
	}
	if budget.RetryAt != nil && budget.RetryAt.After(service.now()) {
		return musicbrainz.SearchResult{}, service.deferMandatoryArtistSearch(ctx, fence, budget.Attempts, *budget.RetryAt, nil)
	}

	var attempt int
	var reservationErr error
	requestCtx := musicbrainz.WithMandatoryArtistSearchDispatch(ctx)
	requestCtx = musicbrainz.WithPreWireCheck(requestCtx, func(ctx context.Context) error {
		provideractivity.MarkStage(ctx, provideractivity.StageReadingCache)
		reserved, err := service.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence)
		if err != nil {
			// A reservation might have committed even if the worker did not
			// receive confirmation. In that case do not dispatch.
			reservationErr = err
			return err
		}
		attempt = reserved
		return nil
	})
	result, err := provider.SearchArtists(requestCtx, intent.Query, intent.Offset, intent.Limit)
	if reservationErr != nil {
		switch {
		case errors.Is(reservationErr, persistence.ErrMandatoryArtistSearchTooEarly) && budget.RetryAt != nil:
			// PostgreSQL is authoritative if the worker's clock thought the retry was due.
			return musicbrainz.SearchResult{}, service.deferMandatoryArtistSearch(ctx, fence, budget.Attempts, *budget.RetryAt, nil)
		case errors.Is(reservationErr, persistence.ErrMandatoryArtistSearchExhausted):
			return musicbrainz.SearchResult{}, reservationErr
		default:
			return musicbrainz.SearchResult{}, service.snoozeUncertainArtistSearch(ctx, time.Time{})
		}
	}
	if err == nil || ctx.Err() != nil {
		return result, err
	}
	var cooldown *musicbrainz.LookupCooldownError
	if attempt == 0 && errors.As(err, &cooldown) {
		retryAt := musicbrainz.MandatoryArtistSearchRetryAfter(err)
		if retryAt.IsZero() {
			retryAt = service.now().Add(cooldown.Remaining)
		}
		return musicbrainz.SearchResult{}, service.deferMandatoryArtistSearch(ctx, fence, budget.Attempts, retryAt, nil)
	}
	if attempt == 0 || attempt >= persistence.MandatoryArtistSearchMaxAttempts || !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		return result, err
	}

	delay := 5 * time.Second
	if attempt == 2 {
		delay = 30 * time.Second
	}
	// Sample up to 10% additive jitter only when scheduling a new retry.
	// Early redeliveries use the persisted absolute time, not another sample.
	jitter := time.Duration(rand.Int64N(int64(delay/10) + 1))
	retryAt := service.now().Add(delay + jitter)
	if providerRetryAt := musicbrainz.MandatoryArtistSearchRetryAfter(err); providerRetryAt.After(retryAt) {
		retryAt = providerRetryAt
	}
	return musicbrainz.SearchResult{}, service.deferMandatoryArtistSearch(ctx, fence, attempt, retryAt, err)
}

func (service *ProviderFetchService) deferMandatoryArtistSearch(ctx context.Context, fence persistence.ProviderDeliveryFence, attempts int, retryAt time.Time, cause error) error {
	// Reattempt only the journal write, using the same fence and deadline.
	// If the first transaction committed but its acknowledgement was lost,
	// the exact fence prevents the second call from changing the schedule.
	var released bool
	for range 2 {
		var err error
		writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		released, err = service.cache.DeferMandatoryArtistSearch(writeCtx, fence, attempts, retryAt)
		cancel()
		if err == nil || ctx.Err() != nil || errors.Is(err, persistence.ErrMandatoryArtistSearchStale) ||
			errors.Is(err, persistence.ErrMandatoryArtistSearchExpired) {
			break
		}
	}
	if !released {
		return service.snoozeUncertainArtistSearch(ctx, retryAt)
	}
	provideractivity.MarkDeferredRetry(ctx, retryAt)
	code, status := "provider_cooldown", 0
	if cause != nil {
		diagnostic := musicBrainzRetryError(ctx, cause, "")
		code, status = ProviderRetryDiagnostic(diagnostic)
	}
	return providerRetryError{
		cause: river.JobSnooze(max(time.Second, retryAt.Sub(service.now()))),
		code:  code, status: status, safe: "The MusicBrainz artist search will retry when the provider is available.",
	}
}

// If the database did not confirm the reservation or release, keep matching
// pending. Let the same River job retry no earlier than the requested deadline
// and after the current claim could still be live. PostgreSQL remains the
// authority for the debit and for any deferral that actually committed.
func (service *ProviderFetchService) snoozeUncertainArtistSearch(ctx context.Context, retryAt time.Time) error {
	now := service.now()
	// Match ClaimProviderOperationDelivery's five-minute lease.
	leaseEnd := now.Add(5*time.Minute + time.Second)
	if leaseEnd.After(retryAt) {
		retryAt = leaseEnd
	}
	provideractivity.MarkDeferredRetry(ctx, retryAt)
	return providerRetryError{
		cause: river.JobSnooze(retryAt.Sub(now)),
		code:  "database_error",
		safe:  "The MusicBrainz artist search will retry after saved delivery state can be checked.",
	}
}
