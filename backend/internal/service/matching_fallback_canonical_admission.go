package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type matchingCanonicalFallbackSearchAdvancer interface {
	AdvanceCanonicalFallbackSearchForDelivery(context.Context, persistence.RiverInserter, uuid.UUID, int, int64,
		persistence.MatchingDeliveryClaim, int64, persistence.MatchingFallbackSearchProof,
		persistence.MatchingFallbackCanonicalStageOutput, persistence.MatchingFallbackUniverse, []persistence.MatchingProviderRequest) (bool, error)
}

func (acquisition *MatchingAcquisitionService) advanceCanonicalFallbackSearch(
	ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int,
	riverJobID int64, claim persistence.MatchingDeliveryClaim, kind string, receipt persistence.MatchingFallbackSearchReceipt,
) (bool, bool, error) {
	universe, err := persistence.MatchingFallbackUniverseFromReceipt(kind, receipt)
	if err != nil {
		return false, true, fmt.Errorf("accepted fallback universe is invalid: %w: %v", ErrInvalidMatchingAcquisitionResponse, err)
	}
	advancer, ok := acquisition.repository.(matchingCanonicalFallbackSearchAdvancer)
	if !ok {
		return false, true, fmt.Errorf("canonical fallback search delivery persistence is unavailable")
	}
	children := make([]persistence.MatchingProviderRequest, 0, len(universe.ReleaseIDs))
	lookups := make([]persistence.MatchingFallbackCanonicalLookup, 0, len(universe.ReleaseIDs))
	for _, id := range universe.ReleaseIDs {
		child, err := acquisition.providers.PrepareOperation(ctx, "release_lookup", id, 0, 0, false)
		if err != nil {
			return false, true, err
		}
		if child == nil || child.ID == uuid.Nil || child.ProviderCacheKey == nil || *child.ProviderCacheKey != "release-lookup:"+id {
			return false, true, fmt.Errorf("prepared release lookup has invalid identity or cache scope")
		}
		children = append(children, persistence.MatchingProviderRequest{Operation: child, Args: ProviderFetchOperationArgs{OperationID: child.ID}})
		lookups = append(lookups, persistence.MatchingFallbackCanonicalLookup{
			ReleaseID: id, RequestID: child.ID, CacheKey: *child.ProviderCacheKey,
		})
	}
	origin := snapshot.Revision + 1
	if len(children) == 0 {
		origin = 0
	}
	output := persistence.MatchingFallbackCanonicalStageOutput{
		CanonicalMode: persistence.MatchingCanonicalFallbackMode, StageIndex: receipt.StageIndex,
		SearchRequestID: receipt.RequestID, OriginHydrationRevision: origin, Lookups: lookups,
	}
	proof := persistence.MatchingFallbackSearchProof{
		StageIndex: receipt.StageIndex, RequestID: receipt.RequestID, PayloadSHA256: receipt.PayloadSHA256,
	}
	changed, err := advancer.AdvanceCanonicalFallbackSearchForDelivery(
		ctx, acquisition.river, runID, attempt, riverJobID, claim, snapshot.Revision, proof, output, universe, children,
	)
	return changed, true, err
}
