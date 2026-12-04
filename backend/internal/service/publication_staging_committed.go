package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// removeCommittedPublicationStaging removes only the private directory named
// by a successfully consumed receipt. It leaves ambiguous or busy work for
// later recovery rather than disturbing another writer or publication.
func removeCommittedPublicationStaging(
	ctx context.Context,
	store publicationStagingStore,
	outputPath string,
	receipt persistence.PublicationPreparedCandidate,
	fileInfo fs.FileInfo,
) (resultErr error) {
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, outputPath)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	staging, err := openPublicationStaging(ctx, root, outputPath, false)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, staging.close()) }()
	if staging.rootIdentity != sourcefs.DirectoryIdentity(receipt.OutputIdentity) {
		return errors.New("publication staging output identity changed")
	}
	work, err := staging.openCandidate(ctx, receipt.DirectoryName)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, work.dir.Close()) }()
	if work.identity != sourcefs.DirectoryIdentity(receipt.DirectoryIdentity) {
		return errors.New("publication staging candidate identity changed")
	}
	quota, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(staging.absolute, publicationStagingQuotaLock))
	if err != nil || !acquired {
		return errors.Join(err, errors.New("publication staging quota lease unavailable"))
	}
	defer func() { resultErr = errors.Join(resultErr, quota.Close()) }()
	files, err := work.readFiles(ctx)
	if err != nil {
		return err
	}
	for _, entry := range files {
		if entry.Name != publicationStagingWitness && entry.Name != publicationStagingWriterLock {
			return errors.New("publication staging candidate contains unexpected files")
		}
	}
	if !slices.ContainsFunc(files, func(entry sourcefs.Entry) bool { return entry.Name == publicationStagingWriterLock }) {
		return errors.New("publication staging writer lease marker is missing")
	}
	lease, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(work.absolute, publicationStagingWriterLock))
	if err != nil || !acquired {
		return errors.Join(err, errors.New("publication staging writer lease unavailable"))
	}
	defer func() {
		if lease != nil {
			resultErr = errors.Join(resultErr, lease.Close())
		}
	}()
	if err := work.verify(ctx); err != nil {
		return err
	}
	referenced, err := store.HasPublicationPreparedCandidate(ctx, work.name)
	if err != nil {
		return err
	}
	if referenced {
		return errors.New("publication staging candidate is still referenced")
	}
	if err := verifyPublicationCandidateMeasurement(ctx, work.dir, publicationStagingWitness, sourcefs.DirectoryIdentity(receipt.FileIdentity), fileInfo); err != nil {
		return err
	}
	if err := work.removeCommittedFile(ctx, publicationStagingWitness, fileInfo); err != nil {
		return err
	}
	if err := lease.Close(); err != nil {
		lease = nil
		return err
	}
	lease = nil
	if err := work.removeCommittedFile(ctx, publicationStagingWriterLock, nil); err != nil {
		return err
	}
	return work.removeEmpty(ctx)
}

func (work *publicationStagingCandidate) removeCommittedFile(ctx context.Context, name string, expected fs.FileInfo) error {
	if err := work.verify(ctx); err != nil {
		return err
	}
	cleanup, cleanable := work.dir.(sourcefs.OutputCleanup)
	mutation, openable := work.dir.(sourcefs.OutputMutation)
	if !cleanable || !openable {
		return errors.New("native publication staging cleanup is unavailable")
	}
	file, err := mutation.OpenExistingRegular(ctx, name)
	if err != nil {
		return err
	}
	info, err := file.Stat(ctx)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if expected != nil {
		info = expected
	}
	if err := cleanup.RemoveOwnedRegular(ctx, name, work.identity, info); err != nil {
		return fmt.Errorf("remove committed publication staging file: %w", err)
	}
	return nil
}
