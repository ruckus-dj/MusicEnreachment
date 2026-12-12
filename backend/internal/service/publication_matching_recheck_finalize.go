package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// FinalizeMatchingRecheckMovedOutputSet captures native proof under the exact
// predecessor and target writer fences of the complete receipt set.
func (service *LibraryPublications) FinalizeMatchingRecheckMovedOutputSet(ctx context.Context, recheckID, epoch uuid.UUID) error {
	if service == nil || service.coordinator == nil {
		return errors.New("matching recheck output settlement is unavailable")
	}
	repository, ok := service.repository.(interface {
		FinalizeMatchingRecheckMovedOutputSet(context.Context, uuid.UUID, uuid.UUID, persistence.AcquireMatchingRecheckPublicationScope,
			func(context.Context, string, persistence.TrackPublication, uuid.UUID) (*persistence.ObsoletePublicationOutputCleanupAdmission, error)) error
	})
	if !ok {
		return errors.New("matching recheck output settlement is unavailable")
	}
	reader, ok := service.settings.(interface {
		GetOutputDirectory(context.Context) (string, bool, error)
	})
	if !ok {
		return errors.New("matching recheck output settings are unavailable")
	}
	return repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheckID, epoch, service.acquireMatchingRecheckPublicationScope,
		func(ctx context.Context, _ string, previous persistence.TrackPublication, claimID uuid.UUID) (_ *persistence.ObsoletePublicationOutputCleanupAdmission, resultErr error) {
			outputRoot, configured, err := reader.GetOutputDirectory(ctx)
			if err != nil {
				return nil, err
			}
			if !configured {
				return nil, errors.New("matching recheck output directory is unavailable")
			}
			root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, outputRoot)
			if err != nil {
				return nil, err
			}
			defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
			return captureObsoletePublicationOutput(ctx, root, outputRoot, previous, claimID)
		})
}

func (service *LibraryPublications) acquireMatchingRecheckPublicationScope(ctx context.Context, endpoints []persistence.MatchingRecheckPublicationEndpoint) (func(), error) {
	resources := []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Shared}}
	for _, endpoint := range endpoints {
		resources = append(resources, publicationWriterResources(endpoint.Epoch, endpoint.PositionID, endpoint.CanonicalKey)...)
	}
	// Acquire sorts and deduplicates all keys before taking any lock.
	return service.coordinator.Acquire(ctx, resources)
}
