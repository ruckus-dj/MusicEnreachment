package catalog

import (
	"context"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

const ArtistQueryPlanVersion = 1

type ArtistTarget struct {
	GroupID       uuid.UUID `json:"group_id"`
	GroupRevision string    `json:"group_revision"`
	Query         string    `json:"query"`
}

type FallbackTarget struct {
	GroupID       uuid.UUID                     `json:"group_id"`
	GroupRevision string                        `json:"group_revision"`
	Plan          policy.TypedFallbackQueryPlan `json:"plan"`
}

// InitialPlan partitions ready groups in input order. Operation preparation
// waits until delivery has checked current membership and Local availability.
type InitialPlan struct {
	Artists   []ArtistTarget
	Fallbacks []FallbackTarget
}

func (plan *InitialPlan) AddGroup(id uuid.UUID, revision string, members []domain.CatalogMember) error {
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return err
	}
	stages, query := Plan(tags, members)
	if query != "" {
		plan.Artists = append(plan.Artists, ArtistTarget{GroupID: id, GroupRevision: revision, Query: query})
		return nil
	}
	plan.Fallbacks = append(plan.Fallbacks, FallbackTarget{GroupID: id, GroupRevision: revision, Plan: stages})
	return nil
}

func (target ArtistTarget) Prepare(ctx context.Context, preparer OperationPreparer) (*persistence.Operation, error) {
	return preparer.PrepareOperation(ctx, "artist_search", target.Query, 0, 1, false)
}

// A typed empty plan goes directly to policy without a provider request.
func (target FallbackTarget) Prepare(ctx context.Context, preparer OperationPreparer) (*persistence.Operation, error) {
	if len(target.Plan.Stages) == 0 {
		return nil, nil
	}
	return PrepareStage(ctx, preparer, target.Plan.Stages[0])
}
