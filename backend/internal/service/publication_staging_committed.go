package service

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
)

// sweepCommittedPublication cleans the already-open private directory after
// settlement. It never uses the destination as cleanup proof.
func (work *publicationStagingCandidate) sweepCommittedPublication(ctx context.Context, store publicationStagingStore) (resultErr error) {
	return work.sweepSettledPublication(ctx, store, "")
}

func (work *publicationStagingCandidate) sweepSettledPublication(ctx context.Context, store publicationStagingStore, unusedCandidate string) (resultErr error) {
	if err := work.verify(ctx); err != nil {
		return err
	}
	staging := work.staging
	quota, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(staging.absolute, publicationStagingQuotaLock))
	if err != nil || !acquired {
		return err // A concurrent sweep can clean up this unreferenced directory.
	}
	defer func() { resultErr = errors.Join(resultErr, quota.Close()) }()
	entries, err := work.readFiles(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name != publicationStagingWriterLock && entry.Name != unusedCandidate {
			return errors.New("committed publication staging contains unexpected files")
		}
	}
	_, _, err = work.sweep(ctx, store)
	return err
}
