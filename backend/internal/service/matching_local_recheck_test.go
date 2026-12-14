package service

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMatchingLocalRecheckAppliesObservationWithoutCandidates(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		bridge bool
	}{
		{name: "bridge enabled", bridge: true},
		{name: "bridge disabled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			position := uuid.New()
			observation := persistence.MatchingRecheckObservation{
				Epoch:                     uuid.New(),
				Generations:               map[uuid.UUID]int64{position: 5},
				DestinationLocalReleaseID: uuid.New(),
				DestinationSlots:          map[persistence.MatchingRecheckSlot]uuid.UUID{{Medium: 1, Position: 2}: position},
			}
			repo := &localRecheckPreflightRepository{observation: observation}
			service := NewMatchingLocalRecheckService(repo, nil)
			if tt.bridge {
				service.publications = unusedLocalRecheckPublicationPreparer{}
				service.river = noOpRiverInserter{}
			}
			if err := service.apply(t.Context(), persistence.MatchingLocalRecheckTarget{},
				[]persistence.MatchingProviderLayoutEvidence{{ProviderSourceID: uuid.New()}},
				persistence.MatchingLayoutDecision{}); err != nil {
				t.Fatal(err)
			}
			got := repo.plan.Observation
			if got.Epoch != observation.Epoch || got.DestinationLocalReleaseID != observation.DestinationLocalReleaseID ||
				!maps.Equal(got.Generations, observation.Generations) || !maps.Equal(got.DestinationSlots, observation.DestinationSlots) {
				t.Fatalf("apply observation = %+v, want %+v", got, observation)
			}
			if len(repo.plan.Publications) != 0 || len(repo.plan.NoOps) != 0 || (repo.plan.PrepareMove != nil) != tt.bridge {
				t.Fatal("apply plan did not preserve bridge behavior")
			}
		})
	}
}

func TestMatchingLocalRecheckPostponesOnStalePreflight(t *testing.T) {
	t.Parallel()

	repo := &localRecheckPreflightRepository{
		preflightErr: fmt.Errorf("stale preflight: %w", persistence.ErrIncomingMatchConflict),
	}
	service := NewMatchingLocalRecheckService(repo, nil)
	if err := service.apply(t.Context(), persistence.MatchingLocalRecheckTarget{},
		[]persistence.MatchingProviderLayoutEvidence{{ProviderSourceID: uuid.New()}},
		persistence.MatchingLayoutDecision{}); err != nil {
		t.Fatal(err)
	}
	if !repo.postponed || repo.applied {
		t.Fatalf("stale preflight: postponed=%t, applied=%t", repo.postponed, repo.applied)
	}
}

type localRecheckPreflightRepository struct {
	matchingLocalRecheckRepository
	observation  persistence.MatchingRecheckObservation
	preflightErr error
	plan         persistence.MatchingRecheckPublicationPlan
	postponed    bool
	applied      bool
}

func (repo *localRecheckPreflightRepository) ReadMatchingLocalRecheckPublicationCandidates(context.Context, persistence.MatchingLocalRecheckTarget,
	persistence.MatchingLayoutDecision, uuid.UUID) (persistence.MatchingLocalRecheckPublicationPreflight, error) {
	return persistence.MatchingLocalRecheckPublicationPreflight{Observation: repo.observation}, repo.preflightErr
}

func (repo *localRecheckPreflightRepository) ApplyMatchingLocalRecheck(_ context.Context, _ persistence.MatchingLocalRecheckTarget,
	_ []persistence.MatchingProviderLayoutEvidence, _ persistence.MatchingLayoutDecision, plan persistence.MatchingRecheckPublicationPlan, _ persistence.RiverInserter) error {
	repo.plan = plan
	repo.applied = true
	return nil
}

func (repo *localRecheckPreflightRepository) PostponeMatchingLocalRecheck(context.Context, persistence.MatchingLocalRecheckTarget, time.Time) error {
	repo.postponed = true
	return nil
}

type unusedLocalRecheckPublicationPreparer struct {
	matchingLocalRecheckPublicationPreparer
}

func (unusedLocalRecheckPublicationPreparer) PrepareMatchingRecheckMovedPublication(context.Context, persistence.MatchingRecheckMoveSnapshot) (persistence.PublicationAdmission, error) {
	panic("unexpected moved publication preparation")
}
