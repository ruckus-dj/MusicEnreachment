package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

type currentFallbackRuntimeRepository interface {
	FinishCurrentFallbackWake(context.Context, persistence.RiverInserter, uuid.UUID, persistence.CurrentFallbackCalculationDelivery, persistence.CurrentFallbackRanker) (bool, error)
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
	AutomaticScoreStore
	PublishCurrentFallbackCalculationForDelivery(context.Context, uuid.UUID, persistence.CurrentFallbackCalculationDelivery, persistence.CurrentFallbackCalculationStart, persistence.CurrentFallbackCalculationResult) (bool, error)
}

// FetchFallbackArtistCatalog is provider-queue work only. The regular fallback
// wake hydrates the accepted IDs and owns the single terminal calculation.
func (acquisition *MatchingAcquisitionService) FetchFallbackArtistCatalog(ctx context.Context, job persistence.FallbackArtistDelivery) error {
	repository, ok := acquisition.repository.(interface {
		FallbackArtistCatalog(context.Context, persistence.FallbackArtistDelivery, *persistence.MatchingFallbackStageFact) (*persistence.FallbackArtistInput, error)
		RecordFallbackArtistOutage(context.Context, persistence.FallbackArtistDelivery) error
	})
	fetch, configured := acquisition.providers.(*ProviderFetchService)
	if !ok || !configured {
		return errors.New("artist catalog acquisition unavailable")
	}
	input, err := repository.FallbackArtistCatalog(ctx, job, nil)
	if err != nil || input == nil {
		return err
	}
	if !time.Now().Before(input.Deadline) {
		return nil
	}
	bounded, cancel := context.WithDeadline(ctx, input.Deadline)
	defer cancel()
	scope, err := fetch.matchingLocalRecheckProviderScope(ctx, input.Source)
	if err != nil {
		return err
	}
	bounded = musicbrainz.WithRequestLimits(bounded, 3, input.Deadline, time.Time{})
	receipt, err := fetch.musicBrainzCatalog(scope).DiscoverArtistCatalog(bounded, input.Members, input.Stage.Query)
	if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
		return stop
	}
	if err != nil {
		if ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
			return nil
		}
		if ctx.Err() == nil && musicbrainz.UnavailableReason(err) != "" {
			if saveErr := repository.RecordFallbackArtistOutage(ctx, job); saveErr != nil {
				return saveErr
			}
		}
		return err
	}
	_, err = repository.FallbackArtistCatalog(ctx, job, &persistence.MatchingFallbackStageFact{
		Stage: input.Stage, Artist: receipt.Artist,
		Result: persistence.MatchingFallbackUniverse{
			Version: persistence.MatchingFallbackUniverseVersion, Kind: input.Stage.Kind,
			ReleaseIDs: receipt.ReleaseIDs, Hits: []persistence.MatchingFallbackUniverseHit{},
		},
	})
	return err
}

// ContinueCurrentFallbackWake claims only the persisted current fallback route,
// before the worker attempts to claim manual or artist acquisition work.
func (acquisition *MatchingAcquisitionService) ContinueCurrentFallbackWake(ctx context.Context, runID uuid.UUID, jobID int64, attempt int) (handled, changed bool, err error) {
	repository, ok := acquisition.repository.(currentFallbackRuntimeRepository)
	if !ok {
		return false, false, nil
	}
	timing := startFallbackTiming()
	handled, delivery, err := repository.ClaimCurrentFallbackWake(ctx, runID, jobID, attempt)
	defer func() { timing.log(ctx, "wake", delivery != nil, changed, err) }()
	if err != nil || delivery == nil {
		return handled, false, err
	}
	delivery.RecheckKey = currentFallbackScoreKey
	if delivery.RetryFresh {
		timing.enter(ctx, "recovery")
		changed, err = repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, *delivery, 0, persistence.ErrCurrentFallbackScopeChanged)
		return true, changed, err
	}
	finish := func() (bool, bool, error) {
		timing.enter(ctx, "cutoff")
		changed, err := repository.FinishCurrentFallbackWake(ctx, acquisition.river, runID, *delivery, RankCurrentFallbackReleases)
		if err != nil {
			timing.enter(ctx, "recovery")
			changed, err = repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, *delivery, 0, err)
		}
		return true, changed, err
	}
	if !time.Now().Before(delivery.Deadline) {
		return finish()
	}
	timing.enter(ctx, "read")
	observed, err := repository.ReadCurrentFallbackReadiness(ctx, runID, RankCurrentFallbackReleases)
	var missing persistence.CurrentFallbackInputMissing
	var blocked persistence.CurrentFallbackProviderFailure
	// The final cursor revisits earlier stages. A complete browse can expose
	// another stage; a partial one leaves the same stage for direct lookups.
	lastBrowse := -1
	replayed := false
	for observed.Revision == delivery.Revision {
		var releases, needed []string
		if errors.As(err, &missing) && missing.StageIndex > lastBrowse {
			releases = mbcatalog.RecordingBrowseReleases(missing.Layouts, missing.Unqueued)
			if delivery.Claim.RecordingDeadline.IsZero() {
				missing.Browse = len(releases) != 0
				break
			}
			if len(missing.Unqueued) == 0 || len(releases) == 0 && lastBrowse >= 0 {
				break
			}
			lastBrowse, needed = missing.StageIndex, missing.Unqueued
		} else if !replayed && errors.As(err, &blocked) && len(blocked.ProbeReleases) != 0 {
			if delivery.Claim.RecordingDeadline.IsZero() {
				// A replacement timer or settlement wake has no MB executor.
				// Keep the cursor and route only the saved probe for replay.
				missing = persistence.CurrentFallbackInputMissing{ReplayProbe: true}
				break
			}
			if !musicbrainz.HasDelivery(ctx) {
				break
			}
			// A crash can separate journal completion from card acceptance.
			// Pass no new targets: only replay of the saved probe is possible,
			// even when just one card is missing. Rebuild readiness after it.
			replayed, releases = true, blocked.ProbeReleases
		} else {
			break
		}
		if !time.Now().Before(delivery.Deadline) {
			return finish()
		}
		source := observed.Target.Projection.Source
		scope := persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}
		timing.enter(ctx, "browse")
		err = acquisition.browseMissingRecordings(ctx, delivery.Claim.RecordingDeadline, scope, releases, needed)
		if err != nil {
			if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
				return true, false, stop
			}
			if musicbrainz.TerminalRequestFailure(err) {
				code, status, safe := musicbrainz.FailureDiagnostic(err)
				if code != "" && safe != "" {
					facts := deliverydiagnostic.Facts{Reason: code, HTTPStatus: status, Role: deliverydiagnostic.RoleProviderResponse}
					changed, err = repository.FailMatchingDelivery(ctx, runID, delivery.Attempt, delivery.JobID, delivery.Claim, safe, facts)
					return true, changed, err
				}
				err = persistence.CurrentFallbackProviderFailure{Recording: true}
			} else if errors.Is(err, ErrMatchingAcquisitionRecordingCardsUnavailable) {
				err = persistence.CurrentFallbackProviderFailure{Recording: true, RetryWindowExpired: true}
			} else if errors.Is(err, mbcatalog.ErrSourceChanged) {
				err = persistence.ErrCurrentFallbackScopeChanged
			}
			break
		}
		timing.enter(ctx, "read")
		observed, err = repository.ReadCurrentFallbackReadiness(ctx, runID, RankCurrentFallbackReleases)
	}
	if finishFallbackAtDeadline(delivery.Deadline, err) {
		return finish()
	}
	switch {
	case err == nil && !observed.Exhausted:
		timing.enter(ctx, "dispatch")
		changed, err = acquisition.advanceCurrentFallbackSearch(ctx, repository, runID, *delivery, observed)
	case err == nil:
		timing.enter(ctx, "dispatch")
		changed, err = repository.DispatchCurrentFallbackCalculationForDelivery(ctx, acquisition.river, runID, *delivery, observed)
	case missing.Browse || missing.ReplayProbe:
		// The local wake set Browse on its copy and broke out of the loop.
		// Extracting the original error again would erase that decision.
		timing.enter(ctx, "dispatch")
		changed, err = repository.WaitForCurrentFallbackInputs(ctx, acquisition.river, runID, *delivery, observed, missing, nil)
	case errors.As(err, &missing):
		timing.enter(ctx, "dispatch")
		operations, prepareErr := mbcatalog.PrepareHydration(ctx, acquisition.providers, missing.Releases, missing.Recordings)
		if prepareErr != nil {
			return true, false, prepareErr
		}
		var children []persistence.MatchingProviderRequest
		for _, op := range operations {
			children = append(children, persistence.MatchingProviderRequest{Operation: op, Args: ProviderFetchOperationArgs{OperationID: op.ID}})
		}
		changed, err = repository.WaitForCurrentFallbackInputs(ctx, acquisition.river, runID, *delivery, observed, missing, children)
	}
	if err != nil {
		if finishFallbackAtDeadline(delivery.Deadline, err) {
			return finish()
		}
		timing.enter(ctx, "recovery")
		changed, err = acquisition.handleCurrentFallbackFailure(ctx, repository, runID, *delivery, observed.Order, err)
	}
	return true, changed, err
}

// Only an acquisition outcome can trigger the final read. In particular,
// crossing the cutoff during a failed database operation must not retry it.
func finishFallbackAtDeadline(deadline time.Time, err error) bool {
	if time.Now().Before(deadline) {
		return false
	}
	var missing persistence.CurrentFallbackInputMissing
	var failure persistence.CurrentFallbackProviderFailure
	return err == nil || errors.As(err, &missing) || errors.As(err, &failure) && failure.RetryWindowExpired
}

func (acquisition *MatchingAcquisitionService) advanceCurrentFallbackSearch(ctx context.Context, repository currentFallbackRuntimeRepository,
	runID uuid.UUID, delivery persistence.CurrentFallbackCalculationDelivery, start persistence.CurrentFallbackCalculationStart,
) (bool, error) {
	if start.NextStage == nil {
		return false, fmt.Errorf("current fallback has no next stage")
	}
	var child persistence.MatchingProviderRequest
	if start.NextStage.Kind != policy.ArtistCatalogStage {
		operation, err := mbcatalog.PrepareStage(ctx, acquisition.providers, *start.NextStage)
		if err != nil {
			return false, err
		}
		child = persistence.MatchingProviderRequest{Operation: operation, Args: ProviderFetchOperationArgs{OperationID: operation.ID}}
	}
	return repository.AdvanceCurrentFallbackSearchForDelivery(ctx, acquisition.river, runID, delivery, start, child)
}

func (acquisition *MatchingAcquisitionService) WorkCurrentFallbackCalculation(ctx context.Context, publisher CurrentFallbackPublisher, runID uuid.UUID, jobID int64, attempt int) (changed bool, err error) {
	repository, ok := acquisition.repository.(currentFallbackRuntimeRepository)
	if !ok {
		return false, fmt.Errorf("current fallback calculation repository is unavailable")
	}
	timing := startFallbackTiming()
	delivery, err := repository.ClaimCurrentFallbackCalculationDelivery(ctx, runID, jobID, attempt)
	defer func() { timing.log(ctx, "calculation", delivery != nil, changed, err) }()
	if err != nil || delivery == nil {
		return false, err
	}
	timing.enter(ctx, "read")
	start, err := repository.ReadCurrentFallbackCalculationStart(ctx, runID, RankCurrentFallbackReleases)
	if err != nil {
		timing.enter(ctx, "recovery")
		return acquisition.handleCurrentFallbackFailure(ctx, repository, runID, *delivery, start.Order, err)
	}
	if !start.Exhausted {
		timing.enter(ctx, "recovery")
		// Only the dispatcher can advance the search after an input change.
		return repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, *delivery, start.Order,
			persistence.ErrCurrentFallbackCalculationInputsChanged)
	}
	if publisher == nil {
		return false, fmt.Errorf("current fallback terminal publisher is unavailable")
	}
	guard := automaticScoreGuard{store: publisher, group: start.Target.GroupID, job: jobID}
	timing.enter(ctx, "layout")
	layout, err := calculateCurrentFallbackLayout(ctx, start.CurrentFallbackCalculationInput, guard.reserve(ctx), start.Pending)
	if err != nil {
		timing.enter(ctx, "recovery")
		if start.Pending != nil {
			if errors.Is(err, persistence.ErrCurrentFallbackCalculationInputsChanged) {
				return repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, *delivery, start.Order, err)
			}
			return false, err
		}
		// The key can drift between dispatch and execution. Only a refused
		// reservation, before the scorer started, can wait for an older run.
		if !layout.reserved && errors.Is(err, persistence.ErrAutomaticScoreBlocked) {
			delivery.BlockedKey = layout.ScoreKey
			delivery.BlockedStart = &start
			delivery.RecheckKey = currentFallbackScoreKey
			return repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, *delivery, start.Order, err)
		}
		return false, guard.interrupted(ctx, err)
	}
	timing.enter(ctx, "terminal")
	if layout.Layout.Decision.Status == MatchingLayoutSelectionIndeterminate {
		return repository.FailMatchingDelivery(ctx, runID, delivery.Attempt, jobID, delivery.Claim,
			"The edition layout could not be calculated safely; review the incoming group.",
			deliverydiagnostic.Facts{NextStep: deliverydiagnostic.NextCheckInputs})
	}
	result, err := CurrentFallbackTerminalResult(start.CurrentFallbackCalculationInput, layout)
	if err != nil {
		return false, err
	}
	// Once scored, only settlement may transfer or retire the reservation.
	hasDecision := result.Scored != nil || start.Pending != nil
	if hasDecision {
		result.RecheckKey = currentFallbackScoreKey
	}
	if err := ctx.Err(); err != nil {
		timing.enter(ctx, "recovery")
		if hasDecision {
			return false, err
		}
		return false, guard.interrupted(ctx, err)
	}
	timing.enter(ctx, "publish")
	changed, err = publisher.PublishCurrentFallbackCalculationForDelivery(ctx, runID, *delivery, start, result)
	if err != nil {
		timing.enter(ctx, "recovery")
		reconsider := *delivery
		reconsider.Scored = result.Scored
		if !hasDecision && (errors.Is(err, persistence.ErrCurrentFallbackCalculationInputsChanged) || errors.Is(err, persistence.ErrIncomingMatchConflict)) {
			if clearErr := publisher.ReleaseAutomaticScore(ctx, start.Target.GroupID, jobID); clearErr != nil {
				return false, errors.Join(err, clearErr)
			}
		}
		return acquisition.handleCurrentFallbackFailure(ctx, repository, runID, reconsider, start.Order, err)
	}
	if !changed && !hasDecision {
		timing.enter(ctx, "recovery")
		return false, publisher.ReleaseAutomaticScore(ctx, start.Target.GroupID, jobID)
	}
	return changed, nil
}

func currentFallbackProviderFacts(provider persistence.CurrentFallbackProviderFailure) deliverydiagnostic.Facts {
	reason := "provider_result_missing"
	if provider.RetryWindowExpired {
		reason = "retry_window_expired"
	}
	return deliverydiagnostic.Facts{
		Reason: reason, Role: deliverydiagnostic.RoleProviderResponse,
		RetryCondition: deliverydiagnostic.RetryDependencyReady, NextStep: deliverydiagnostic.NextCheckInputs,
	}
}

func (acquisition *MatchingAcquisitionService) handleCurrentFallbackFailure(ctx context.Context, repository currentFallbackRuntimeRepository,
	runID uuid.UUID, delivery persistence.CurrentFallbackCalculationDelivery, order int64, cause error,
) (bool, error) {
	var provider persistence.CurrentFallbackProviderFailure
	if errors.As(cause, &provider) {
		if provider.RetryWindowExpired {
			return repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, delivery, order, cause)
		}
		if provider.RequestID != uuid.Nil {
			return repository.FailMatchingDeliveryForProviderDependency(ctx, runID, delivery.Attempt, delivery.JobID, delivery.Claim, provider.RequestID, provider.Recording)
		}
		facts := currentFallbackProviderFacts(provider)
		if provider.Recording {
			return repository.FailMatchingDelivery(ctx, runID, delivery.Attempt, delivery.JobID, delivery.Claim,
				"Required MusicBrainz recording cards did not become available in time; retry matching or review the incoming group.", facts)
		}
		return repository.FailMatchingDelivery(ctx, runID, delivery.Attempt, delivery.JobID, delivery.Claim,
			"Required MusicBrainz data did not become available in time; retry matching or review the incoming group.", facts)
	}
	return repository.ReconsiderCurrentFallbackDelivery(ctx, acquisition.river, runID, delivery, order, cause)
}
