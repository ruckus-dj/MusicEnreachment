package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func (service *ProviderFetchService) recordMusicBrainzLookupIssue(ctx context.Context, ticket persistence.ProviderRefreshTicket, cause error) error {
	if cause == nil || ctx.Err() != nil {
		return cause
	}
	issue, handled, err := service.musicBrainzLookupIssue(ticket, cause)
	if err != nil {
		return err
	}
	if !handled {
		return cause
	}
	if err := service.cache.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue); err != nil {
		return fmt.Errorf("save MusicBrainz lookup status: %w", err)
	}
	return cause
}

func (service *ProviderFetchService) musicBrainzLookupIssue(ticket persistence.ProviderRefreshTicket, cause error) (persistence.MusicBrainzLookupIssue, bool, error) {
	var replacement *musicbrainz.EntityReplacementError
	issue := persistence.MusicBrainzLookupIssue{ObservedAt: service.now().UTC()}
	switch {
	case errors.Is(cause, musicbrainz.ErrEntityNotFound):
		issue.Status = persistence.MusicBrainzLookupNotFound
	case errors.As(cause, &replacement):
		if ticket.CacheKey != replacement.Kind+"-lookup:"+replacement.FromMBID {
			return issue, true, deliverydiagnostic.WithFacts(
				errors.New("musicbrainz replacement does not match the requested key"),
				deliverydiagnostic.Facts{
					Reason: "invalid_response", Stage: deliverydiagnostic.StageProcessingResponse,
					Action: deliverydiagnostic.ActionDecodeResponse, Role: deliverydiagnostic.RoleProviderResponse,
				},
			)
		}
		issue.Status = persistence.MusicBrainzLookupReplacementPending
		issue.ReplacementMBID = replacement.ToMBID
	default:
		return issue, false, nil
	}
	return issue, true, nil
}

// failMusicBrainzLookupIssue atomically settles authoritative direct lookup
// failures. A handled result must never fall back to a generic failure.
func (service *ProviderFetchService) failMusicBrainzLookupIssue(ctx context.Context, operations *Operations, operation *persistence.Operation, epoch int64, ticket persistence.ProviderRefreshTicket, cause error) (bool, error) {
	issue, handled, err := service.musicBrainzLookupIssue(ticket, cause)
	if !handled || err != nil {
		return handled, err
	}
	stage := "provider_entity_not_found"
	safe := "MusicBrainz no longer returns this entry. Local links and files were kept."
	outcome := deliverydiagnostic.NewOutcome("provider_result_missing", http.StatusNotFound)
	if issue.Status == persistence.MusicBrainzLookupReplacementPending {
		stage = "provider_entity_replacement_pending"
		safe = "MusicBrainz reports a replacement. Local links and files have not changed."
		outcome = deliverydiagnostic.NewOutcome("provider_result_replaced", http.StatusMovedPermanently)
	}
	outcome.FillMissing(deliverydiagnostic.FactsOf(cause))
	outcome = providerOutcomeAtStage(outcome, providerObservedStage(ctx))
	if err := operations.failForProviderDeliveryWithLookupIssue(ctx, operation, epoch, stage, safe, ticket, issue, outcome); err != nil {
		cause := fmt.Errorf("save MusicBrainz lookup status and fail operation: %w", err)
		if operation.RiverJobID != nil {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, releaseErr := service.cache.ReleaseMusicBrainzLookupDeliveryForRetry(releaseCtx, persistence.ProviderDeliveryFence{
				OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: *operation.RiverJobID, ExecutionEpoch: epoch,
			})
			cause = deliverydiagnostic.WithCleanup(cause, releaseErr)
		}
		return true, cause
	}
	return true, nil
}
