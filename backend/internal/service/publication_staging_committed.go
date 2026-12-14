package service

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// sweepCommittedPublication requests cleanup after settlement. It never uses
// the destination as cleanup proof.
func (work *publicationStagingCandidate) sweepCommittedPublication(ctx context.Context, store publicationStagingStore) error {
	return work.sweepSettledPublication(ctx, store, "", persistence.PublicationFileIdentity{})
}

func (work *publicationStagingCandidate) sweepSettledPublication(
	ctx context.Context,
	store publicationStagingStore,
	unusedCandidate string,
	expected persistence.PublicationFileIdentity,
) (resultErr error) {
	if repository, ok := store.(publicationWorkspaceCleanupRepository); ok {
		// The caller has released the install lease. Close this directory
		// handle too so Windows can finish removing it before row retirement.
		if err := work.dir.Close(); err != nil {
			return err
		}
		return work.cleanRegisteredWorkspace(ctx, repository)
	}
	// In-memory staging fixtures have no durable registration to fence.
	if err := work.verify(ctx); err != nil {
		return err
	}
	staging := work.staging
	quota, err := tools.TryExistingPublicationStagingLease(ctx, staging.dir, publicationStagingQuotaLock)
	if errors.Is(err, fs.ErrNotExist) {
		// The staging directory can be remounted without the technical quota
		// lock. Reestablish it for this authorized cleanup, not its writer lease.
		lock, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(staging.absolute, publicationStagingQuotaLock))
		if err != nil || !acquired {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	} else {
		if err != nil || quota == nil {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, quota.Close()) }()
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	if referenced, err := store.HasPublicationPreparedCandidate(ctx, work.name); err != nil || referenced {
		return err
	}
	lease, err := tools.TryExistingPublicationStagingLease(ctx, work.dir, publicationStagingWriterLock)
	if err != nil || lease == nil {
		return err
	}
	defer func() {
		if lease != nil {
			resultErr = errors.Join(resultErr, lease.Close())
		}
	}()
	leaseInfo, err := publicationWriterLeaseInfo(ctx, lease)
	if err != nil {
		return err
	}
	measured := make(map[string]fs.FileInfo)
	if unusedCandidate != "" {
		info, digest, err := observePublicationCandidate(ctx, work.dir, unusedCandidate, true)
		if err != nil || !matchesPreparedPublicationStamp(info, expected) || digest != expected.SHA256 {
			return errors.Join(err, errors.New("superseded publication candidate no longer matches its receipt"))
		}
		measured[unusedCandidate] = info
	}
	if err := work.removeMeasuredFiles(ctx, measured, publicationStagingWriterLock); err != nil {
		return err
	}
	// Still under the quota lock. Close before removal for Windows sharing.
	err = lease.Close()
	lease = nil
	if err != nil {
		return err
	}
	cleanup, ok := work.dir.(sourcefs.OutputCleanup)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	if err := cleanup.RemoveOwnedRegular(ctx, publicationStagingWriterLock, leaseInfo); err != nil {
		return err
	}
	return work.removeEmpty(ctx)
}

func publicationWriterLeaseInfo(ctx context.Context, lease sourcefs.RegularFile) (fs.FileInfo, error) {
	info, err := lease.Stat(ctx)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return nil, errors.New("unexpected contents in publication writer lease marker")
	}
	return info, nil
}

func (work *publicationStagingCandidate) cleanRegisteredWorkspace(ctx context.Context, repository publicationWorkspaceCleanupRepository) error {
	id, err := uuid.Parse(work.name)
	if err != nil {
		return err
	}
	workspace := persistence.PublicationWorkspace{
		ID:           id,
		RootPath:     filepath.Dir(filepath.Dir(work.staging.absolute)),
		RelativePath: path.Join(publicationStagingTechnicalDir, publicationStagingDir, work.name),
	}
	// If River, a receipt, or another cleanup still owns the row, leave
	// it for the scheduled janitor. Never fall back to unjournaled unlink.
	_, err = repository.WithPublicationWorkspaceCleanup(ctx, workspace, func(
		ctx context.Context, row persistence.PublicationWorkspaceCleanupRow, journal persistence.PublicationWorkspaceCleanupJournal,
	) error {
		return cleanRegisteredPublicationWorkspace(ctx, row, journal, sourcefs.NewOutputOpener())
	})
	return err
}
