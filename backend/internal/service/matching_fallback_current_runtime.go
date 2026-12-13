package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

type currentFallbackRuntimeRepository interface {
	ClaimCurrentFallbackWake(context.Context, uuid.UUID, int64, int) (bool, *persistence.CurrentFallbackCalculationDelivery, error)
	ClaimCurrentFallbackCalculationDelivery(context.Context, uuid.UUID, int64, int) (*persistence.CurrentFallbackCalculationDelivery, error)
	ReadCurrentFallbackReadiness(context.Context, uuid.UUID, persistence.CurrentFallbackRanker) (persistence.CurrentFallbackCalculationStart, error)
	ReadCurrentFallbackCalculationStart(context.Context, uuid.UUID, persistence.CurrentFallbackRanker) (persistence.CurrentFallbackCalculationStart, error)
	DispatchCurrentFallbackCalculationForDelivery(context.Context, persistence.RiverInserter, uuid.UUID, persistence.CurrentFallbackCalculationDelivery, persistence.CurrentFallbackCalculationStart) (bool, error)
	WaitForCurrentFallbackInputs(context.Context, persistence.RiverInserter, uuid.UUID, persistence.CurrentFallbackCalculationDelivery, persistence.CurrentFallbackCalculationStart, persistence.CurrentFallbackInputMissing, []persistence.MatchingProviderRequest) (bool, error)
	AdvanceCurrentFallbackSearchForDelivery(context.Context, persistence.RiverInserter, uuid.UUID, persistence.CurrentFallbackCalculationDelivery, persistence.CurrentFallbackCalculationStart, persistence.MatchingProviderRequest) (bool, error)
	ReconsiderCurrentFallbackDelivery(context.Context, persistence.RiverInserter, uuid.UUID, persistence.CurrentFallbackCalculationDelivery, int64, error) (bool, error)
	FailMatchingDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, string, deliverydiagnostic.Facts) (bool, error)
	FailMatchingDeliveryForProviderDependency(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, uuid.UUID, bool) (bool, error)
}

type CurrentFallbackPublisher interface {
	PublishCurrentFallbackCalculationForDelivery(context.Context, uuid.UUID, persistence.CurrentFallbackCalculationDelivery, persistence.CurrentFallbackCalculationStart, persistence.CurrentFallbackCalculationResult) (bool, error)
}

// ContinueCurrentFallbackWake claims only the persisted current fallback route,
// before the worker attempts to claim manual or artist acquisition work.
func (acquisition *MatchingAcquisitionService) ContinueCurrentFallbackWake(ctx context.Context, runID uuid.UUID, jobID int64, attempt int) (bool, bool, error) {
	repository, ok := acquisition.repository.(currentFallbackRuntimeRepository)
	if !ok {
		return false, false, nil
	}
	handled, delivery, err := repository.ClaimCurrentFallbackWake(ctx, runID, jobID, attempt)
	if err != nil || delivery == nil {
		return handled, false, err
	}
	if delivery.RetryFresh {
		changed, err := repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, *delivery, 0, persistence.ErrCurrentFallbackScopeChanged)
		return true, changed, err
	}
	observed, err := repository.ReadCurrentFallbackReadiness(ctx, runID, RankCurrentFallbackReleases)
	var missing persistence.CurrentFallbackInputMissing
	var changed bool
	switch {
	case err == nil:
		changed, err = repository.DispatchCurrentFallbackCalculationForDelivery(ctx, acquisition.river, runID, *delivery, observed)
	case errors.As(err, &missing):
		var children []persistence.MatchingProviderRequest
		for _, lookup := range []struct {
			kind string
			ids  []string
		}{{"release_lookup", missing.Releases}, {"recording_lookup", missing.Recordings}} {
			for _, id := range lookup.ids {
				child, err := acquisition.prepareCurrentFallbackProvider(ctx, lookup.kind, id, 0, 0)
				if err != nil {
					return true, false, err
				}
				children = append(children, child)
			}
		}
		changed, err = repository.WaitForCurrentFallbackInputs(ctx, acquisition.river, runID, *delivery, observed, missing, children)
	}
	if err != nil {
		changed, err = acquisition.handleCurrentFallbackFailure(ctx, repository, runID, *delivery, observed.Order, err)
	}
	return true, changed, err
}

func (acquisition *MatchingAcquisitionService) WorkCurrentFallbackCalculation(ctx context.Context, publisher CurrentFallbackPublisher, runID uuid.UUID, jobID int64, attempt int) (bool, error) {
	repository, ok := acquisition.repository.(currentFallbackRuntimeRepository)
	if !ok {
		return false, fmt.Errorf("current fallback calculation repository is unavailable")
	}
	delivery, err := repository.ClaimCurrentFallbackCalculationDelivery(ctx, runID, jobID, attempt)
	if err != nil || delivery == nil {
		return false, err
	}
	start, err := repository.ReadCurrentFallbackCalculationStart(ctx, runID, RankCurrentFallbackReleases)
	if err != nil {
		return acquisition.handleCurrentFallbackFailure(ctx, repository, runID, *delivery, start.Order, err)
	}
	layout, err := CalculateCurrentFallbackLayout(ctx, start.CurrentFallbackCalculationInput)
	if err != nil {
		return false, err
	}
	if layout.Layout.Decision.Status == MatchingLayoutSelectionIndeterminate {
		return repository.FailMatchingDelivery(ctx, runID, delivery.Attempt, jobID, delivery.Claim,
			"The edition layout could not be calculated safely; review the incoming group.",
			deliverydiagnostic.Facts{NextStep: deliverydiagnostic.NextCheckInputs})
	}
	var changed bool
	if !start.Exhausted && !layout.Layout.Decision.FullEdition {
		if start.NextStage == nil {
			return false, fmt.Errorf("current fallback calculation has no next stage")
		}
		stage := *start.NextStage
		kind, _, known := policy.ProviderKindForFallbackStage(stage.Kind)
		if !known {
			return false, fmt.Errorf("current fallback next stage has an invalid kind")
		}
		child, err := acquisition.prepareCurrentFallbackProvider(ctx, kind, stage.Query, stage.Offset, stage.Limit)
		if err != nil {
			return false, err
		}
		changed, err = repository.AdvanceCurrentFallbackSearchForDelivery(ctx, acquisition.river, runID, *delivery, start, child)
		if err != nil {
			return acquisition.handleCurrentFallbackFailure(ctx, repository, runID, *delivery, start.Order, err)
		}
		return changed, nil
	}
	if publisher == nil {
		return false, fmt.Errorf("current fallback terminal publisher is unavailable")
	}
	result, err := CurrentFallbackTerminalResult(start.CurrentFallbackCalculationInput, layout)
	if err != nil {
		return false, err
	}
	changed, err = publisher.PublishCurrentFallbackCalculationForDelivery(ctx, runID, *delivery, start, result)
	if err != nil {
		return acquisition.handleCurrentFallbackFailure(ctx, repository, runID, *delivery, start.Order, err)
	}
	return changed, nil
}

func (acquisition *MatchingAcquisitionService) prepareCurrentFallbackProvider(ctx context.Context, kind, value string, offset, limit int) (persistence.MatchingProviderRequest, error) {
	kind = strings.TrimPrefix(kind, "provider_")
	op, err := acquisition.providers.PrepareOperation(ctx, kind, value, offset, limit, false)
	if err != nil {
		return persistence.MatchingProviderRequest{}, err
	}
	if op == nil || op.ID == uuid.Nil {
		return persistence.MatchingProviderRequest{}, fmt.Errorf("current fallback provider operation has no identity")
	}
	return persistence.MatchingProviderRequest{Operation: op, Args: ProviderFetchOperationArgs{OperationID: op.ID}}, nil
}

func (acquisition *MatchingAcquisitionService) handleCurrentFallbackFailure(ctx context.Context, repository currentFallbackRuntimeRepository,
	runID uuid.UUID, delivery persistence.CurrentFallbackCalculationDelivery, order int64, cause error,
) (bool, error) {
	var provider persistence.CurrentFallbackProviderFailure
	if errors.As(cause, &provider) {
		if provider.RequestID != uuid.Nil {
			return repository.FailMatchingDeliveryForProviderDependency(ctx, runID, delivery.Attempt, delivery.JobID, delivery.Claim, provider.RequestID, provider.Recording)
		}
		facts := deliverydiagnostic.Facts{
			Reason: "retry_window_expired", Role: deliverydiagnostic.RoleProviderResponse,
			RetryCondition: deliverydiagnostic.RetryDependencyReady, NextStep: deliverydiagnostic.NextCheckInputs,
		}
		if provider.Recording {
			return repository.FailMatchingDelivery(ctx, runID, delivery.Attempt, delivery.JobID, delivery.Claim,
				"Required MusicBrainz recording cards did not become available in time; retry matching or review the incoming group.", facts)
		}
		return repository.FailMatchingDelivery(ctx, runID, delivery.Attempt, delivery.JobID, delivery.Claim,
			"Required MusicBrainz data did not become available in time; retry matching or review the incoming group.", facts)
	}
	return repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, delivery, order, cause)
}
