package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// MatchingLocalLayoutStage binds the common layout decision to the exact Local
// catalog and shortlist projections it used. The digests must be checked again
// in the transaction that consumes the decision.
type MatchingLocalLayoutStage struct {
	Stage        MatchingLayoutStage
	Assignments  []MatchingDecisionAssignment
	HeaderDigest string
	ReleaseIDs   []uuid.UUID
	LayoutDigest string
}

// CalculateLayout scores candidates after the provider closes its snapshot.
func (service *MatchingLocalCatalogSnapshotService) CalculateLayout(
	ctx context.Context, captures []persistence.IncomingGroupingCapture, threshold float64, attempt *localComparison,
) (MatchingLocalLayoutStage, error) {
	if service == nil || service.provider == nil {
		return MatchingLocalLayoutStage{}, errors.New("local matching selection is unavailable")
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	candidates, err := service.provider.Candidates(ctx, members, domain.Default)
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	stage, err := attempt.score(ctx, persistence.MatchingLayoutTarget{Captures: captures, Threshold: threshold}, candidates)
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	return MatchingLocalLayoutStage{
		Stage:        stage,
		Assignments:  matchingLayoutReviewAssignments(candidates.Layouts, stage),
		HeaderDigest: candidates.Local.HeaderDigest,
		ReleaseIDs:   candidates.Local.ReleaseIDs,
		LayoutDigest: candidates.Local.LayoutDigest,
	}, nil
}
