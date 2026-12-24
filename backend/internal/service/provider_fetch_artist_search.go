package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

func (service *ProviderFetchService) executeMandatoryArtistSearch(ctx context.Context, operations *Operations, operation *persistence.Operation, jobID int64, riverAttempt int) error {
	var intent providerFetchIntent
	decoder := json.NewDecoder(bytes.NewReader(operation.InputSnapshot))
	decoder.DisallowUnknownFields()
	if operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil || operation.ProviderCacheKey == nil ||
		decoder.Decode(&intent) != nil || intent.SchemaVersion != 1 ||
		intent.MBID != "" || intent.Discography || intent.InitialAcquisition || intent.RematchCandidate || intent.TTLRefresh {
		return cancelStaleMandatoryArtistSearch()
	}
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return service.handleMandatoryArtistSearchJournalError(ctx, err, time.Time{})
	}
	if config.Identity != *operation.ProviderConfigurationIdentity {
		return cancelStaleMandatoryArtistSearch()
	}
	fence, source, err := service.cache.ClaimMandatoryArtistSearchDelivery(ctx, operation.ID, operation.Attempt, jobID)
	if err != nil {
		return service.handleMandatoryArtistSearchJournalError(ctx, err, time.Time{})
	}
	if fence.ExecutionEpoch == 0 {
		return fmt.Errorf("provider operation delivery is already claimed")
	}
	delivery := provideractivity.Delivery{OperationID: operation.ID, RiverJobID: jobID, Attempt: riverAttempt, ExecutionEpoch: fence.ExecutionEpoch}
	ctx = provideractivity.WithDelivery(ctx, delivery)
	provideractivity.MarkStageForDelivery(delivery, provideractivity.StageReadingCache)
	defer provideractivity.ClearDelivery(delivery)
	operations.notify(operation.ID)

	settled, err := service.settleMandatoryArtistSearch(ctx, operations, fence, "provider_result_reused")
	if settled || err != nil {
		return err
	}
	provider, err := service.factory.MusicBrainzForConfig(ctx, config)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, fence.ExecutionEpoch, err)
	}
	result, err := service.searchArtistsForDelivery(ctx, provider, intent, fence)
	if err != nil {
		var snooze *river.JobSnoozeError
		var cancel *river.JobCancelError
		if errors.As(err, &snooze) || errors.As(err, &cancel) {
			return err
		}
		if errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
			return service.handleMandatoryArtistSearchJournalError(ctx, err, time.Time{})
		}
		return service.failProviderOperation(ctx, operations, operation, fence.ExecutionEpoch, err)
	}
	provideractivity.MarkStage(ctx, provideractivity.StageProcessingResponse)
	graph, err := NormalizeMusicBrainzArtistSearch(result)
	if err != nil {
		return service.failProviderOperation(ctx, operations, operation, fence.ExecutionEpoch, fmt.Errorf("%w: %w", musicbrainz.ErrInvalidResponse, err))
	}
	provideractivity.MarkStage(ctx, provideractivity.StageSavingResult)
	err = service.cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: persistence.ProviderRefreshTicket{
			ProviderSourceID: source.ID, ProviderID: source.ProviderID,
			ConfigurationIdentity: source.ConfigurationIdentity, CacheKey: *operation.ProviderCacheKey,
		},
		Delivery: &fence, FetchedAt: service.now().UTC(), Payload: result.Raw, Graph: graph,
		Revision: result.Created.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		// If receipt acceptance was uncertain, keep it available for replay.
		return service.handleMandatoryArtistSearchJournalError(ctx, err, time.Time{})
	}
	settled, err = service.settleMandatoryArtistSearch(ctx, operations, fence, "provider_response_saved")
	if settled || err != nil {
		return err
	}
	return service.snoozeUncertainArtistSearch(ctx, time.Time{})
}

type mandatoryArtistSearchFailureRepository interface {
	FailMandatoryArtistSearchDelivery(context.Context, persistence.ProviderDeliveryFence, persistence.RiverInserter, deliverydiagnostic.Outcome, func(*persistence.Operation) error) (bool, error)
}

func (operations *Operations) failMandatoryArtistSearchDelivery(ctx context.Context, operation *persistence.Operation, epoch int64, stage, safe string, outcome deliverydiagnostic.Outcome) error {
	fence, transition, err := operations.providerFailureTransition(operation, epoch, stage, safe)
	if err != nil {
		return err
	}
	repository, ok := operations.repository.(mandatoryArtistSearchFailureRepository)
	if !ok {
		return errors.New("mandatory artist search failure fencing is unavailable")
	}
	outcome = providerFailureOutcome(ctx, outcome)
	changed, err := repository.FailMandatoryArtistSearchDelivery(ctx, fence, operations.river, outcome, transition)
	return operations.finishProviderFailure(ctx, fence.OperationID, outcome, changed, err)
}

func cancelStaleMandatoryArtistSearch() error {
	return river.JobCancel(errors.New("the required MusicBrainz artist search no longer owns the matching request"))
}

func (service *ProviderFetchService) handleMandatoryArtistSearchJournalError(ctx context.Context, err error, retryAt time.Time) error {
	// A replacement claim is not proof that the matching scope is obsolete.
	// In particular, a deferral can have committed before its acknowledgement
	// was lost, leaving the same River job as the valid future delivery.
	if errors.Is(err, persistence.ErrMandatoryArtistSearchStale) && !errors.Is(err, persistence.ErrMandatoryArtistSearchDeliveryChanged) {
		return cancelStaleMandatoryArtistSearch()
	}
	return service.snoozeUncertainArtistSearch(ctx, retryAt)
}

func (service *ProviderFetchService) settleMandatoryArtistSearch(ctx context.Context, operations *Operations, fence persistence.ProviderDeliveryFence, stage string) (bool, error) {
	settled, err := service.cache.SettleAcceptedMandatoryArtistSearch(ctx, fence, service.river, stage)
	if err != nil {
		return false, service.handleMandatoryArtistSearchJournalError(ctx, err, time.Time{})
	}
	if settled {
		operations.notify(fence.OperationID)
	}
	return settled, nil
}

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
		return musicbrainz.SearchResult{}, persistence.ErrMandatoryArtistSearchStale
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
	// Only an explicit pre-wire refusal proves that a successfully charged
	// attempt was never sent. An uncertain reservation keeps its debit.
	if errors.Is(reservationErr, persistence.ErrCatalogDisabled) || (reservationErr == nil && errors.Is(err, persistence.ErrCatalogDisabled)) {
		return musicbrainz.SearchResult{}, service.deferMusicBrainzDelivery(ctx, time.Time{}, persistence.ErrCatalogDisabled, func(ctx context.Context, retryAt time.Time) (bool, error) {
			return service.cache.PauseMusicBrainzDelivery(ctx, fence, budget, attempt, retryAt)
		})
	}
	if reservationErr != nil {
		switch {
		case errors.Is(reservationErr, persistence.ErrMandatoryArtistSearchTooEarly) && budget.RetryAt != nil:
			// PostgreSQL is authoritative if the worker's clock thought the retry was due.
			return musicbrainz.SearchResult{}, service.deferMandatoryArtistSearch(ctx, fence, budget.Attempts, *budget.RetryAt, nil)
		case errors.Is(reservationErr, persistence.ErrMandatoryArtistSearchExhausted),
			errors.Is(reservationErr, persistence.ErrMandatoryArtistSearchStale):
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
	return service.deferMusicBrainzDelivery(ctx, retryAt, cause, func(ctx context.Context, retryAt time.Time) (bool, error) {
		return service.cache.DeferMandatoryArtistSearch(ctx, fence, attempts, retryAt)
	})
}

func (service *ProviderFetchService) deferMusicBrainzDelivery(ctx context.Context, retryAt time.Time, cause error, release func(context.Context, time.Time) (bool, error)) error {
	disabled := errors.Is(cause, persistence.ErrCatalogDisabled)
	if disabled {
		// The paused queue blocks claims until re-enabled. Allow an immediate
		// resume without spending River attempts or waiting out the claim.
		retryAt = service.now().Add(time.Second)
		ctx = context.WithoutCancel(ctx)
	}
	// Reattempt only the journal write, using the same fence and deadline.
	// If the first transaction committed but its acknowledgement was lost,
	// the exact fence prevents the second call from changing the schedule.
	var released bool
	var err error
	for range 2 {
		writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		released, err = release(writeCtx, retryAt)
		cancel()
		if err == nil || ctx.Err() != nil || errors.Is(err, persistence.ErrMandatoryArtistSearchStale) ||
			errors.Is(err, persistence.ErrMandatoryArtistSearchExpired) {
			break
		}
	}
	if !released || err != nil {
		return service.handleMandatoryArtistSearchJournalError(ctx, err, retryAt)
	}
	provideractivity.MarkDeferredRetry(ctx, retryAt)
	if disabled {
		return providerRetryError{cause: river.JobSnooze(time.Second), code: "inputs_changed", safe: "MusicBrainz is disabled. The request will resume when enabled."}
	}
	code, status := "provider_cooldown", 0
	if cause != nil {
		diagnostic := musicBrainzRetryError(ctx, cause, "")
		code, status = ProviderRetryDiagnostic(diagnostic)
	}
	return deliverydiagnostic.WithFacts(providerRetryError{
		cause: river.JobSnooze(max(time.Second, retryAt.Sub(service.now()))),
		code:  code, status: status, safe: "The MusicBrainz artist search will retry when the provider is available.",
	}, deliverydiagnostic.FactsOf(cause))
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
		safe:  "The MusicBrainz request will retry after saved delivery state can be checked.",
	}
}
