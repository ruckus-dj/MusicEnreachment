package service

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type retiredPublicationStagingStore interface {
	publicationStagingStore
	ListRetiredPublicationStaging(context.Context) ([]persistence.RetiredPublicationStaging, error)
	FinishRetiredPublicationStaging(context.Context, uuid.UUID) error
}

func sweepRetiredPublicationStaging(ctx context.Context, repository publicationExecutorRepository) error {
	store, ok := repository.(retiredPublicationStagingStore)
	if !ok {
		return nil
	}
	retired, err := store.ListRetiredPublicationStaging(ctx)
	if err != nil {
		return err
	}
	for _, batch := range retired {
		finished, sweepErr := sweepRetiredPublicationStagingBatch(ctx, store, batch)
		if sweepErr == nil && finished {
			sweepErr = store.FinishRetiredPublicationStaging(ctx, batch.Token)
		}
		err = errors.Join(err, sweepErr)
	}
	return err
}

func sweepRetiredPublicationStagingBatch(
	ctx context.Context,
	store publicationStagingStore,
	batch persistence.RetiredPublicationStaging,
) (_ bool, resultErr error) {
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, batch.OldRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	rootID, err := root.Identity(ctx)
	if err != nil {
		return false, err
	}
	// A reset authorizes cleanup solely in the old, verified filesystem.
	// Do not even traverse a replacement tree at the same path.
	matchesRoot := false
	for _, evidence := range batch.Directories {
		matchesRoot = matchesRoot || rootID == sourcefs.DirectoryIdentity(evidence.OutputIdentity)
	}
	if !matchesRoot {
		return true, nil
	}
	staging, err := openPublicationStaging(ctx, root, batch.OldRoot, false)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, staging.close()) }()
	lock, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(staging.absolute, publicationStagingQuotaLock))
	if err != nil || !acquired {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	finished := true
	for _, evidence := range batch.Directories {
		if staging.rootIdentity != sourcefs.DirectoryIdentity(evidence.OutputIdentity) {
			continue
		}
		work, err := staging.openCandidate(ctx, evidence.DirectoryName)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if work.identity != sourcefs.DirectoryIdentity(evidence.DirectoryIdentity) {
			// A directory with this name exists, but reset does not own it.
			if err := work.dir.Close(); err != nil {
				return false, err
			}
			continue
		}
		_, retained, err := work.sweep(ctx, store)
		if err := errors.Join(err, work.dir.Close()); err != nil {
			return false, err
		}
		finished = finished && !retained
	}
	return finished, nil
}
