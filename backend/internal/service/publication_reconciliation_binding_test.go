package service

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type bindingPublicationReconciliationRepository struct {
	publicationReconciliationServiceRepository
	providerDelta *persistence.PublicationMusicBrainzDelta
}

func (repo *bindingPublicationReconciliationRepository) ReadPublicationReconciliationSnapshot(
	ctx context.Context,
	guard persistence.PendingPublicationUpdate,
) (*persistence.PublicationReconciliationSnapshot, error) {
	snapshot, err := repo.publicationReconciliationServiceRepository.ReadPublicationReconciliationSnapshot(ctx, guard)
	if snapshot != nil {
		snapshot.ProviderDelta = repo.providerDelta
	}
	return snapshot, err
}

func TestPublicationBindingChangeServiceAcknowledgesOnlyAfterProviderDelta(t *testing.T) {
	t.Parallel()
	guard := persistence.PendingPublicationUpdate{
		OutputEpoch: uuid.New(), PositionID: uuid.New(), ObservedGeneration: 1,
	}
	repo := &bindingPublicationReconciliationRepository{
		publicationReconciliationServiceRepository: publicationReconciliationServiceRepository{
			facts: &persistence.PublicationReconciliationContext{
				ReleaseID: uuid.New(), RequestedGeneration: 1, HasCurrentPublication: true,
			},
			decision: persistence.PublicationReconciliationDecision{
				Action: persistence.BindingCheckedWithoutAutomaticAction,
				Noop:   &persistence.PublicationReconciliationNoop{},
			},
			ackResult: true,
		},
	}
	service := newLibraryPublications(repo, nil, nil, tools.Platform{}).
		WithPublicationCoordinator(publication.NewCoordinator())
	if err := service.ReconcilePublication(t.Context(), guard); err != nil || repo.ackCalls != 1 {
		t.Fatalf("binding-only reconciliation: acknowledgements=%d error=%v", repo.ackCalls, err)
	}
	repo.providerDelta = &persistence.PublicationMusicBrainzDelta{}
	// No provider admission dependencies are configured. The binding
	// observation must not acknowledge pending work past a failed rewrite plan.
	if err := service.ReconcilePublication(t.Context(), guard); err == nil ||
		!strings.Contains(err.Error(), "provider reconciliation dependencies are unavailable") || repo.ackCalls != 1 {
		t.Fatalf("provider priority: acknowledgements=%d error=%v", repo.ackCalls, err)
	}
}
