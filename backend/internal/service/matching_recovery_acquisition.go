package service

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type recoveryRouter interface {
	MatchingRecoverySource(context.Context, uuid.UUID) (persistence.AutomaticFallbackProviderSource, error)
	RouteEmptyArtistRecovery(context.Context, persistence.RiverInserter, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase, *persistence.MatchingRecoveryResult) (bool, error)
}

func (a *MatchingAcquisitionService) routeRecovery(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot,
	runID uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim,
	phase persistence.MatchingAcquisitionPhase, initial []byte, version int,
) (bool, error) {
	intent := snapshot.Intent
	router, ok := a.repository.(recoveryRouter)
	if !ok || intent.FenceVersion != 2 || len(intent.LayoutTarget) == 0 {
		return a.repository.ParkMatchingAcquisitionForDelivery(ctx, runID, attempt, jobID, claim, snapshot.Revision, phase)
	}
	if len(intent.Targets) != 1 {
		return false, ErrInvalidMatchingAcquisitionResponse
	}
	captures, _, err := persistence.DecodeMatchingLayoutTarget(intent.LayoutTarget, intent.Targets[0].GroupID, MatchingLayoutPolicyVersion)
	if err != nil {
		return false, err
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return false, err
	}
	if version == 0 {
		return router.RouteEmptyArtistRecovery(ctx, a.river, runID, attempt, jobID, claim, snapshot.Revision, phase, nil)
	}
	fetch, ok := a.providers.(*ProviderFetchService)
	if !ok {
		return false, ErrMatchingAcquisitionReceiptMissing
	}
	source, err := router.MatchingRecoverySource(ctx, runID)
	if err != nil {
		return false, err
	}
	scope, err := fetch.matchingLocalRecheckProviderScope(ctx, source)
	if err != nil {
		return false, err
	}
	d, deps, err := fetch.discoverRecovery(ctx, scope, captures, members, intent.InitialProviderInputs[0].CacheKey, initial)
	if err != nil {
		return false, err
	}
	if d == nil {
		return a.repository.ParkMatchingAcquisitionForDelivery(ctx, runID, attempt, jobID, claim, snapshot.Revision, phase)
	}
	result := persistence.MatchingRecoveryResult{Dependencies: *deps}
	if !d.Truncated && len(d.Shortlist) != 0 {
		projection, err := fetch.hydrateRecoveryShortlist(ctx, scope, d.Shortlist)
		if err != nil {
			return false, err
		}
		if projection.CanonicalDependencies == nil {
			return false, ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
		result.Dependencies, err = persistence.MergeMatchingCanonicalDependencies(result.Dependencies, *projection.CanonicalDependencies)
		if err != nil {
			return false, err
		}
		result.ReleaseIDs = d.Shortlist
	}
	result.Evidence, err = json.Marshal(d)
	if err != nil {
		return false, err
	}
	return router.RouteEmptyArtistRecovery(ctx, a.river, runID, attempt, jobID, claim, snapshot.Revision, phase, &result)
}
