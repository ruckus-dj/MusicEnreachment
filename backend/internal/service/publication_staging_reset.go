package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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
	if !filepath.IsAbs(batch.OldRoot) || filepath.Clean(batch.OldRoot) != batch.OldRoot {
		return false, errors.New("retired publication staging root is invalid")
	}
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, batch.OldRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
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
	lock, acquired, err := tryRetiredStagingLease(ctx, staging.dir, staging.absolute, publicationStagingQuotaLock)
	if err != nil || !acquired {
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

type retiredStagingLease interface {
	Stat(context.Context) (fs.FileInfo, error)
	Close() error
}

type retiredStagingPathLease struct{ *os.File }

func (lease retiredStagingPathLease) Stat(context.Context) (fs.FileInfo, error) {
	return lease.File.Stat()
}

func tryRetiredStagingLease(ctx context.Context, dir sourcefs.OutputDirectory, path, name string) (retiredStagingLease, bool, error) {
	if runtime.GOOS != "windows" {
		mutation, ok := dir.(sourcefs.OutputMutation)
		if !ok {
			return nil, false, errors.New("native staging traversal is unavailable")
		}
		lease, err := mutation.OpenExistingRegular(ctx, name)
		if err != nil {
			return nil, false, err
		}
		var acquired bool
		err = lease.Borrow(ctx, func(file *os.File) error {
			var err error
			acquired, err = tools.TryPublicationStagingLease(file)
			return err
		})
		if err != nil || !acquired {
			return nil, false, errors.Join(err, lease.Close())
		}
		return lease, true, nil
	}

	// Windows expresses the lease as exclusive sharing at open, not as a lock
	// acquired on an already-open file. The platform helper rejects reparse
	// points; require an existing marker rather than creating one on demand.
	reader, ok := dir.(sourcefs.OutputDirectoryReader)
	if !ok {
		return nil, false, errors.New("native staging enumeration is unavailable")
	}
	entries, err := reader.ReadDir(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, entry := range entries {
		if entry.Name == name && entry.Kind == sourcefs.KindRegular {
			file, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(path, name))
			if err != nil || !acquired {
				return nil, false, err
			}
			return retiredStagingPathLease{file}, true, nil
		}
	}
	return nil, false, fmt.Errorf("existing regular lease %q is required", name)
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
	lease, acquired, err := tryRetiredStagingLease(ctx, work.dir, work.absolute, publicationStagingWriterLock)
	if err != nil || !acquired {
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
	leaseInfo, err := lease.Stat(ctx)
	if err != nil {
		return false, err
	}
	if !leaseInfo.Mode().IsRegular() || leaseInfo.Size() != 0 {
		return false, errors.New("unexpected contents in publication writer lease marker")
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
	if err := cleanup.RemoveOwnedRegular(ctx, evidence.FileName, work.identity, info); err != nil {
		return false, err
	}
	err = lease.Close()
	lease = nil
	if err != nil {
		return false, err
	}
	if err := cleanup.RemoveOwnedRegular(ctx, publicationStagingWriterLock, work.identity, leaseInfo); err != nil {
		return false, err
	}
	return true, work.removeEmpty(ctx)
}
