package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

func (service *ProviderFetchService) executeMandatoryArtistSearch(ctx context.Context, operations *Operations, operation *persistence.Operation, jobID int64, riverAttempt int) error {
	if !musicbrainz.HasDelivery(ctx) {
		return persistence.ErrMusicBrainzDeliveryJournal
	}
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
		return mandatoryArtistSearchJournalError(err)
	}
	if config.Identity != *operation.ProviderConfigurationIdentity {
		return cancelStaleMandatoryArtistSearch()
	}
	fence, source, err := service.cache.ClaimMandatoryArtistSearchDelivery(ctx, operation.ID, operation.Attempt, jobID)
	if err != nil {
		return mandatoryArtistSearchJournalError(err)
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
	ctx = persistence.WithMusicBrainzTickets(ctx)
	requestCtx := persistence.WithMandatoryArtistReservation(musicbrainz.WithMandatoryArtistSearchDispatch(ctx), fence)
	result, err := provider.SearchArtists(requestCtx, intent.Query, intent.Offset, intent.Limit)
	switch {
	case musicbrainz.DeliveryDeferred(ctx), errors.Is(err, musicbrainz.ErrDeliveryDeferred):
		return musicbrainz.ErrDeliveryDeferred
	case errors.Is(err, persistence.ErrMandatoryArtistSearchStale):
		return mandatoryArtistSearchJournalError(err)
	case errors.Is(err, persistence.ErrCatalogDisabled):
		budget, readErr := service.cache.ReadMandatoryArtistSearchBudget(ctx, fence)
		if readErr != nil || budget == nil {
			return mandatoryArtistSearchJournalError(readErr)
		}
		return service.pauseMusicBrainzDelivery(ctx, func(ctx context.Context, retryAt time.Time) (bool, error) {
			return service.cache.PauseMusicBrainzDelivery(ctx, fence, budget, 0, retryAt)
		})
	case errors.Is(err, persistence.ErrMandatoryArtistSearchExhausted):
		return service.failProviderOperation(ctx, operations, operation, fence.ExecutionEpoch, persistence.ErrMandatoryArtistSearchExhausted)
	case errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal), errors.Is(err, persistence.ErrMandatoryArtistSearchTooEarly):
		return err
	case err != nil:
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
		Delivery: &fence, FetchedAt: persistence.MusicBrainzFetchedAt(ctx, service.now().UTC()), Payload: result.Raw, Graph: graph,
		Revision: result.Created.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		// If receipt acceptance was uncertain, keep it available for replay.
		return mandatoryArtistSearchJournalError(err)
	}
	settled, err = service.settleMandatoryArtistSearch(ctx, operations, fence, "provider_response_saved")
	if settled || err != nil {
		return err
	}
	return persistence.ErrMusicBrainzDeliveryJournal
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

func mandatoryArtistSearchJournalError(err error) error {
	// A replacement claim is not proof that the matching scope is obsolete.
	// In particular, a deferral can have committed before its acknowledgement
	// was lost. Leave the ownership decision to the durable fence.
	if errors.Is(err, persistence.ErrMandatoryArtistSearchStale) && !errors.Is(err, persistence.ErrMandatoryArtistSearchDeliveryChanged) {
		return cancelStaleMandatoryArtistSearch()
	}
	return providerRetryError{
		cause: errors.Join(persistence.ErrMusicBrainzDeliveryJournal, err),
		code:  "database_error",
		safe:  persistence.ErrMusicBrainzDeliveryJournal.Error(),
	}
}

func (service *ProviderFetchService) settleMandatoryArtistSearch(ctx context.Context, operations *Operations, fence persistence.ProviderDeliveryFence, stage string) (bool, error) {
	settled, err := service.cache.SettleAcceptedMandatoryArtistSearch(ctx, fence, service.river, stage)
	if err != nil {
		return false, mandatoryArtistSearchJournalError(err)
	}
	if settled {
		operations.notify(fence.OperationID)
	}
	return settled, nil
}

// A disabled queue cannot claim work. Park the unsent request until the
// catalog is enabled again, without spending an HTTP attempt.
func (service *ProviderFetchService) pauseMusicBrainzDelivery(ctx context.Context, release func(context.Context, time.Time) (bool, error)) error {
	retryAt := service.now().Add(time.Second)
	ctx = context.WithoutCancel(ctx)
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
		return mandatoryArtistSearchJournalError(err)
	}
	provideractivity.MarkDeferredRetry(ctx, retryAt)
	return providerRetryError{cause: river.JobSnooze(time.Second), code: "provider_unavailable", safe: "MusicBrainz is disabled. The request will resume when enabled."}
}
