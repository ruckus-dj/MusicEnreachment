package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// FinalizeMatchingRecheckMovedOutputSet captures native proof under the same
// publication coordinator fence used by the legacy broad finalizer.
func (service *LibraryPublications) FinalizeMatchingRecheckMovedOutputSet(ctx context.Context, recheckID, epoch uuid.UUID) error {
	if service == nil || service.coordinator == nil {
		return errors.New("matching recheck output settlement is unavailable")
	}
	repository, ok := service.repository.(interface {
		FinalizeMatchingRecheckMovedOutputSet(context.Context, uuid.UUID, uuid.UUID, func(context.Context, string, persistence.TrackPublication, uuid.UUID) (*persistence.ObsoletePublicationOutputCleanupAdmission, error)) error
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
	unlock, err := service.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: GlobalPublicationMutationResource, Mode: publication.Exclusive}})
	if err != nil {
		return err
	}
	defer unlock()
	return repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheckID, epoch,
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
