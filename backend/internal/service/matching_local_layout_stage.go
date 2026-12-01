package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// MatchingLocalLayoutStage binds the common layout decision to the exact Local
// catalog and shortlist projections it used. The digests must be checked again
// in the transaction that consumes the decision.
type MatchingLocalLayoutStage struct {
	Stage        MatchingLayoutStage
	HeaderDigest string
	ReleaseIDs   []uuid.UUID
	LayoutDigest string
}

// CalculateLayout ranks headers and hydrates at most the shortlist limit from
// one read-only snapshot. Layout scoring runs after that transaction closes.
func (service *MatchingLocalCatalogSnapshotService) CalculateLayout(
	ctx context.Context, captures []persistence.IncomingGroupingCapture, threshold float64,
) (MatchingLocalLayoutStage, error) {
	if service == nil || service.repository == nil {
		return MatchingLocalLayoutStage{}, errors.New("local matching selection is unavailable")
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	var shortlist []string
	var releaseIDs []uuid.UUID
	selection, err := service.repository.ReadMatchingLocalSelection(ctx, func(headers []persistence.MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
		rankHeaders := make([]MatchingReleaseHeader, 0, len(headers))
		releaseByKey := make(map[string]uuid.UUID, len(headers))
		for _, header := range headers {
			rankHeaders = append(rankHeaders, localShortlistHeader(header))
			releaseByKey[header.ProviderKey] = header.ReleaseID
		}
		ranked, err := RankMatchingReleaseShortlist(members, rankHeaders)
		if err != nil {
			return nil, err
		}
		ids := make([]uuid.UUID, 0, len(ranked))
		for _, key := range ranked {
			id := releaseByKey[key]
			if id == uuid.Nil {
				return nil, fmt.Errorf("shortlisted Local edition %q has no provider identity", key)
			}
			ids = append(ids, id)
		}
		shortlist, releaseIDs = ranked, ids
		return ids, nil
	})
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	stage, err := CalculateMatchingLayoutStage(
		ctx, captures, shortlist, persistence.ProviderMatchingSnapshot{Releases: selection.Layouts.Releases}, nil, nil, threshold,
	)
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	return MatchingLocalLayoutStage{
		Stage: stage, HeaderDigest: selection.HeaderDigest, ReleaseIDs: releaseIDs, LayoutDigest: selection.Layouts.Digest,
	}, nil
}
