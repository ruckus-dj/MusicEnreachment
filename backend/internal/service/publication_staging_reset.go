package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type retiredPublicationStagingStore interface {
	publicationStagingStore
	ListRetiredPublicationStagingPage(context.Context, *persistence.RetiredPublicationStagingCursor) ([]persistence.RetiredPublicationStaging, error)
	FinishRetiredPublicationStaging(context.Context, uuid.UUID) error
}

// RetiredPublicationStagingSweeper revisits prepared-file evidence left by
// committed output resets. Its owner runs startup and scheduled passes serially.
type RetiredPublicationStagingSweeper struct {
	store  retiredPublicationStagingStore
	cursor *persistence.RetiredPublicationStagingCursor
}

func NewRetiredPublicationStagingSweeper(repository *persistence.SetupManagerRepository) *RetiredPublicationStagingSweeper {
	return &RetiredPublicationStagingSweeper{store: repository}
}

// Sweep attempts at most one page, advancing past blocked journals and
// returning to the beginning after reaching the end.
func (sweeper *RetiredPublicationStagingSweeper) Sweep(ctx context.Context) error {
	return sweeper.sweep(ctx, sweepRetiredPublicationStagingBatch)
}

func (sweeper *RetiredPublicationStagingSweeper) sweep(
	ctx context.Context,
	cleanBatch func(context.Context, publicationStagingStore, persistence.RetiredPublicationStaging) (bool, error),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	retired, err := sweeper.store.ListRetiredPublicationStagingPage(ctx, sweeper.cursor)
	if err != nil {
		return err
	}
	var resultErr error
	for _, batch := range retired {
		if err := ctx.Err(); err != nil {
			return errors.Join(resultErr, err)
		}
		sweeper.cursor = &persistence.RetiredPublicationStagingCursor{CreatedAt: batch.CreatedAt, Token: batch.Token}
		finished, sweepErr := cleanBatch(ctx, sweeper.store, batch)
		if sweepErr == nil && finished {
			sweepErr = sweeper.store.FinishRetiredPublicationStaging(ctx, batch.Token)
		}
		resultErr = errors.Join(resultErr, sweepErr)
		if err := ctx.Err(); err != nil {
			return errors.Join(resultErr, err)
		}
	}
	if len(retired) < persistence.RetiredPublicationStagingPageSize {
		sweeper.cursor = nil
	}
	return resultErr
}

func sweepRetiredPublicationStagingBatch(
	ctx context.Context,
	store publicationStagingStore,
	batch persistence.RetiredPublicationStaging,
) (_ bool, resultErr error) {
	if !filepath.IsAbs(batch.OldRoot) || filepath.Clean(batch.OldRoot) != batch.OldRoot {
		return false, errors.New("retired publication staging root is invalid")
	}
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, batch.OldRoot)
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	staging, err := openPublicationStaging(ctx, root, batch.OldRoot, false)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, staging.close()) }()
	if err := staging.verify(ctx); err != nil {
		return false, err
	}
	lock, err := tools.TryExistingPublicationStagingLease(ctx, staging.dir, publicationStagingQuotaLock)
	if err != nil || lock == nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	finished := true
	var sweepErr error
	for _, evidence := range batch.Directories {
		done, err := sweepRetiredPublicationCandidate(ctx, store, staging, batch.OldRoot, evidence)
		finished = finished && done
		if err != nil {
			sweepErr = errors.Join(sweepErr, fmt.Errorf("preserving retired publication staging directory %q: %w", evidence.DirectoryName, err))
		}
	}
	return finished, sweepErr
}

func sweepRetiredPublicationCandidate(
	ctx context.Context,
	store publicationStagingStore,
	staging *publicationStaging,
	outputPath string,
	evidence persistence.RetiredPublicationStagingDirectory,
) (_ bool, resultErr error) {
	if evidence.OutputPath != outputPath ||
		evidence.FileName == "" || evidence.FileName == "." || evidence.FileName == ".." ||
		strings.ContainsAny(evidence.FileName, "/\\:\x00") ||
		evidence.FileName == publicationStagingWriterLock ||
		evidence.MTime == nil || evidence.SizeBytes == nil || *evidence.SizeBytes < 0 {
		return false, errors.New("incomplete or invalid prepared-file metadata")
	}
	work, err := staging.openCandidate(ctx, evidence.DirectoryName)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, work.dir.Close()) }()
	if err := work.verify(ctx); err != nil {
		return false, err
	}
	lease, err := tools.TryExistingPublicationStagingLease(ctx, work.dir, publicationStagingWriterLock)
	if err != nil || lease == nil {
		return false, err
	}
	defer func() {
		if lease != nil {
			resultErr = errors.Join(resultErr, lease.Close())
		}
	}()
	if err := work.verify(ctx); err != nil {
		return false, err
	}
	leaseInfo, err := publicationWriterLeaseInfo(ctx, lease)
	if err != nil {
		return false, err
	}
	if referenced, err := store.HasPublicationPreparedCandidate(ctx, work.name); err != nil || referenced {
		return false, err
	}
	mutation, canOpen := work.dir.(sourcefs.OutputMutation)
	cleanup, canRemove := work.dir.(sourcefs.OutputCleanup)
	if !canOpen || !canRemove {
		return false, errors.New("native staging cleanup is unavailable")
	}
	files, err := work.readFiles(ctx)
	if err != nil {
		return false, err
	}
	// A receipt describes one prepared regular file, not authority to empty
	// a replacement directory or discard its unrelated contents.
	for _, entry := range files {
		if entry.Kind != sourcefs.KindRegular || (entry.Name != publicationStagingWriterLock && entry.Name != evidence.FileName) {
			return false, errors.New("unexpected contents in prepared publication staging directory")
		}
	}
	file, err := mutation.OpenExistingRegular(ctx, evidence.FileName)
	if err != nil {
		return false, err
	}
	info, err := file.Stat(ctx)
	if err := errors.Join(err, file.Close()); err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || !fileversion.Same(info.Size(), info.ModTime(), *evidence.SizeBytes, time.UnixMicro(*evidence.MTime)) {
		return false, errors.New("prepared publication file metadata changed")
	}
	if err := cleanup.RemoveOwnedRegular(ctx, evidence.FileName, info); err != nil {
		return false, err
	}
	err = lease.Close()
	lease = nil
	if err != nil {
		return false, err
	}
	if err := cleanup.RemoveOwnedRegular(ctx, publicationStagingWriterLock, leaseInfo); err != nil {
		return false, err
	}
	return true, work.removeEmpty(ctx)
}
