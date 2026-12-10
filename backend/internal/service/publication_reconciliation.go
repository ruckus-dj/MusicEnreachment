package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type publicationReconciliationRepository interface {
	ResolvePublicationReconciliationContext(context.Context, persistence.PublicationReconciliationDeliveryGuard) (*persistence.PublicationReconciliationContext, error)
	EvaluatePublicationReconciliationCurrent(context.Context, uuid.UUID, persistence.PublicationReconciliationDeliveryGuard, string, string) (persistence.PublicationReconciliationDecision, error)
	AcknowledgePublicationReconciliationNoop(context.Context, persistence.PublicationReconciliationDeliveryGuard, *persistence.PublicationReconciliationNoop) (bool, error)
	AcknowledgePublicationReconciliationUnpublished(context.Context, uuid.UUID, persistence.PublicationReconciliationDeliveryGuard) (bool, error)
}

type publicationReconciliationBusyParker interface {
	ParkPublicationReconciliationBusyAttempt(context.Context, persistence.PublicationReconciliationDeliveryGuard, int64, string) (bool, error)
}

type pendingPublicationUpdatesRepository interface {
	ReadPendingPublicationUpdate(context.Context, uuid.UUID, uuid.UUID) (*persistence.PublicationReconciliationDeliveryGuard, error)
	ListPendingPublicationUpdates(context.Context) ([]persistence.PublicationReconciliationDeliveryGuard, error)
}

// ApplyPendingPublicationChanges plans one position's pending work without
// creating a reconciliation delivery. Only a concrete publication admission
// creates an operation and job.
func (service *LibraryPublications) ApplyPendingPublicationChanges(ctx context.Context, epoch, positionID uuid.UUID) error {
	repository, err := service.pendingPublicationUpdates()
	if err != nil {
		return err
	}
	guard, err := repository.ReadPendingPublicationUpdate(ctx, epoch, positionID)
	if err != nil {
		return fmt.Errorf("read pending publication update: %w", err)
	}
	if guard == nil {
		return nil
	}
	return service.ReconcilePublication(ctx, *guard)
}

// DrainPendingPublicationChanges visits each pending position once, leaving
// failed decisions durable and returning their errors after processing the batch.
func (service *LibraryPublications) DrainPendingPublicationChanges(ctx context.Context) error {
	repository, err := service.pendingPublicationUpdates()
	if err != nil {
		return err
	}
	pending, err := repository.ListPendingPublicationUpdates(ctx)
	if err != nil {
		return fmt.Errorf("list pending publication updates: %w", err)
	}
	var failures []error
	for _, update := range pending {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		// Re-read so a completed request or newly retained attempt can be skipped.
		if err := service.ApplyPendingPublicationChanges(ctx, update.OutputEpoch, update.PositionID); err != nil {
			failures = append(failures, fmt.Errorf("apply pending publication update for %s: %w", update.PositionID, err))
		}
	}
	return errors.Join(failures...)
}

func (service *LibraryPublications) pendingPublicationUpdates() (pendingPublicationUpdatesRepository, error) {
	if service == nil || service.repository == nil {
		return nil, errors.New("plan pending publication updates: service is unavailable")
	}
	repository, ok := service.repository.(pendingPublicationUpdatesRepository)
	if !ok {
		return nil, errors.New("plan pending publication updates: repository is unavailable")
	}
	return repository, nil
}

// ReconcilePublication plans an existing delivery or a pending generation.
// The legacy worker owns claim release on errors for its claimed deliveries.
func (service *LibraryPublications) ReconcilePublication(ctx context.Context, guard persistence.PublicationReconciliationDeliveryGuard) error {
	if service == nil || service.repository == nil {
		return fmt.Errorf("reconcile publication: service is unavailable")
	}
	repository, ok := service.repository.(publicationReconciliationRepository)
	if !ok {
		return fmt.Errorf("reconcile publication: reconciliation repository is unavailable")
	}
	facts, err := repository.ResolvePublicationReconciliationContext(ctx, guard)
	if err != nil {
		return fmt.Errorf("resolve publication reconciliation context: %w", err)
	}
	if facts == nil || facts.ReleaseID == uuid.Nil || facts.RequestedGeneration <= 0 {
		return fmt.Errorf("reconcile publication: reconciliation context is incomplete")
	}
	if facts.HasActiveAttempt {
		if guard.OperationID == uuid.Nil && guard.RiverJobID == 0 {
			// A publication attempt started after this pending guard was read.
			// Keep the request intact for the attempt's completion notification.
			return nil
		}
		parked, err := parkBusyReconciliation(ctx, service.repository, guard, facts.RequestedGeneration)
		if err != nil {
			return fmt.Errorf("park reconciliation with retained publication attempt: %w", err)
		}
		if !parked {
			return fmt.Errorf("reconcile publication: retained-attempt condition changed; retry delivery")
		}
		return nil
	}
	if facts.HasCurrentPublication {
		if reader, ok := service.repository.(interface {
			ReadPublicationMusicBrainzDelta(context.Context, persistence.PublicationReconciliationDeliveryGuard) (*persistence.PublicationMusicBrainzDelta, error)
		}); ok {
			delta, err := reader.ReadPublicationMusicBrainzDelta(ctx, guard)
			if err != nil {
				return fmt.Errorf("read publication reconciliation provider delta: %w", err)
			}
			if delta != nil {
				admitted, err := service.reconcileProviderDelta(ctx, facts.ReleaseID, guard, delta)
				if err != nil {
					return err
				}
				if admitted {
					return nil
				}
			}
		}
		return service.reconcileCurrentPublication(ctx, repository, facts.ReleaseID, guard)
	}

	return service.acknowledgeUnpublishedPublication(ctx, repository, facts.ReleaseID, guard)
}

func (service *LibraryPublications) acknowledgeUnpublishedPublication(ctx context.Context, repository publicationReconciliationRepository, releaseID uuid.UUID, guard persistence.PublicationReconciliationDeliveryGuard) error {
	if service.coordinator == nil {
		return fmt.Errorf("acknowledge unpublished publication reconciliation: publication coordinator is unavailable")
	}
	unlock, err := service.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: GlobalPublicationMutationResource, Mode: publication.Exclusive}})
	if err != nil {
		return fmt.Errorf("acquire unpublished publication reconciliation coordinator: %w", err)
	}
	acknowledged, ackErr := repository.AcknowledgePublicationReconciliationUnpublished(ctx, releaseID, guard)
	unlock()
	if ackErr != nil {
		return fmt.Errorf("acknowledge unpublished publication reconciliation: %w", ackErr)
	}
	if !acknowledged {
		return fmt.Errorf("reconcile publication: unpublished proof changed before acknowledgement; retry delivery")
	}
	return nil
}

func (service *LibraryPublications) reconcileCurrentPublication(ctx context.Context, repository publicationReconciliationRepository, releaseID uuid.UUID, guard persistence.PublicationReconciliationDeliveryGuard) error {
	endpoint, configuration := "", ""
	if reader, ok := service.settings.(matchingConfigurationReader); ok {
		config, err := reader.GetMusicBrainzConfig(ctx)
		if err != nil {
			return fmt.Errorf("read MusicBrainz configuration for publication reconciliation: %w", err)
		}
		endpoint, configuration = musicBrainzEndpoint(config), config.Identity
	}
	if service.coordinator == nil {
		return fmt.Errorf("reconcile current publication: publication coordinator is unavailable")
	}
	unlock, err := service.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: GlobalPublicationMutationResource, Mode: publication.Exclusive}})
	if err != nil {
		return fmt.Errorf("acquire publication reconciliation coordinator: %w", err)
	}
	decision, err := repository.EvaluatePublicationReconciliationCurrent(ctx, releaseID, guard, endpoint, configuration)
	unlock()
	if err != nil {
		return fmt.Errorf("evaluate current publication reconciliation: %w", err)
	}
	switch decision.Action {
	case persistence.AudioUpgradeRequired:
		operationID, err := service.admitAutomaticAudioUpgrade(ctx, releaseID, guard.PositionID, guard)
		if err != nil {
			return fmt.Errorf("admit automatic audio upgrade: %w", err)
		}
		if operationID == uuid.Nil {
			return fmt.Errorf("reconcile current publication: audio-upgrade admission returned no operation; retry delivery")
		}
		return nil
	case persistence.AllNoop:
		if decision.Noop == nil {
			return fmt.Errorf("reconcile current publication: all-noop decision has no witness")
		}
		unlock, err := service.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: GlobalPublicationMutationResource, Mode: publication.Exclusive}})
		if err != nil {
			return fmt.Errorf("acquire publication no-op acknowledgement coordinator: %w", err)
		}
		acknowledged, ackErr := repository.AcknowledgePublicationReconciliationNoop(ctx, guard, decision.Noop)
		unlock()
		if ackErr != nil {
			return fmt.Errorf("acknowledge current publication no-op: %w", ackErr)
		}
		if !acknowledged {
			return fmt.Errorf("reconcile current publication: no-op proof changed before acknowledgement; retry delivery")
		}
		return nil
	default:
		return fmt.Errorf("reconcile current publication: invalid reconciliation action %d", decision.Action)
	}
}

func parkBusyReconciliation(ctx context.Context, candidate any, guard persistence.PublicationReconciliationDeliveryGuard, generation int64) (bool, error) {
	parker, ok := candidate.(publicationReconciliationBusyParker)
	if !ok {
		return false, fmt.Errorf("reconcile publication: busy-attempt parking is unavailable")
	}
	return parker.ParkPublicationReconciliationBusyAttempt(ctx, guard, generation, persistence.PublicationReconciliationBusyAttemptReason)
}
