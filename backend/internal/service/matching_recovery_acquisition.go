package service

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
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
	captures, _, err := persistence.DecodeMatchingLayoutTarget(intent.LayoutTarget, intent.Targets[0].GroupID)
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
	provider := fetch.musicBrainzCatalog(scope)
	provider.Transport = catalogTransport{service: fetch, recovery: true}
	provider.Initial = &mbcatalog.InitialSearch{Key: intent.InitialProviderInputs[0].CacheKey, Payload: initial}
	candidates, err := provider.Candidates(ctx, members, domain.Default)
	if err != nil {
		return false, err
	}
	d := candidates.Recovery
	if d == nil {
		return a.repository.ParkMatchingAcquisitionForDelivery(ctx, runID, attempt, jobID, claim, snapshot.Revision, phase)
	}
	result := persistence.MatchingRecoveryResult{Dependencies: *candidates.CanonicalDependencies, ReleaseIDs: candidates.Shortlist}
	result.Evidence, err = json.Marshal(d)
	if err != nil {
		return false, err
	}
	return router.RouteEmptyArtistRecovery(ctx, a.river, runID, attempt, jobID, claim, snapshot.Revision, phase, &result)
}
