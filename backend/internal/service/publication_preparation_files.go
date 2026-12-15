package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

// preparedPublicationFiles is live producer evidence, not a durable receipt.
// The caller holds .writer for its lifetime. A failed in-place edit can
// establish cleanup evidence only through the previously opened file.
type preparedPublicationFiles struct {
	work          *publicationStagingCandidate
	candidateName string
	candidate     fs.FileInfo
	scratch       map[string]fs.FileInfo
}

func (files *preparedPublicationFiles) measure(ctx context.Context, filename string) (fs.FileInfo, error) {
	name := filepath.Base(filename)
	if filepath.Dir(filename) != files.work.absolute || !validSimpleStagingCandidateName(name) {
		return nil, errors.New("publication preparation file is outside private staging")
	}
	// Recording a stamp after a completed write is cleanup bookkeeping, not
	// permission to continue the preparation after its deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := files.work.verify(ctx); err != nil {
		return nil, err
	}
	info, _, err := observePublicationCandidate(ctx, files.work.dir, name, false)
	if err != nil {
		return nil, err
	}
	if _, ok := fileversion.Observe(info); !ok {
		return nil, errors.New("publication preparation file has no observable version")
	}
	return info, nil
}

func (preparation PublicationSimplePreparation) rememberCreatedCandidate(ctx context.Context, filename string) error {
	files := preparation.preparedFiles
	if files == nil {
		return nil
	}
	if filename != filepath.Join(files.work.absolute, files.candidateName) || files.candidate != nil {
		return errors.New("unexpected new publication preparation candidate")
	}
	info, err := files.measure(ctx, filename)
	if err == nil {
		files.candidate = info
	}
	return err
}

func (preparation PublicationSimplePreparation) copyPreparationCandidate(ctx context.Context, source, destination string) error {
	if files := preparation.preparedFiles; files != nil {
		if destination != filepath.Join(files.work.absolute, files.candidateName) || files.candidate != nil {
			return errors.New("unexpected new publication preparation candidate")
		}
		return copyCurrentPublication(source, destination, func(created fs.FileInfo) error {
			info, err := files.measureCopy(ctx, destination, created)
			if err == nil {
				files.candidate = info
			}
			return err
		})
	}
	return copyCurrentPublication(source, destination)
}

func (preparation PublicationSimplePreparation) copyPreparationScratch(ctx context.Context, source, destination string) error {
	if files := preparation.preparedFiles; files != nil {
		return copyCurrentPublication(source, destination, files.recordScratchCopy(ctx, destination))
	}
	if err := copyCurrentPublication(source, destination); err != nil {
		return err
	}
	if preparation.rememberScratch != nil {
		return preparation.rememberScratch(ctx, destination)
	}
	return nil
}

func (files *preparedPublicationFiles) recordScratchCopy(ctx context.Context, filename string) func(fs.FileInfo) error {
	return func(created fs.FileInfo) error {
		info, err := files.measureCopy(ctx, filename, created)
		if err == nil {
			files.scratch[filepath.Base(filename)] = info
		}
		return err
	}
}

func (files *preparedPublicationFiles) measureCopy(ctx context.Context, filename string, created fs.FileInfo) (fs.FileInfo, error) {
	info, err := files.measure(ctx, filename)
	if err != nil {
		return nil, err
	}
	if !samePublicationCandidateMeasurement(created, info) {
		return nil, sourcefs.ErrRegisteredArtifactChanged
	}
	return info, nil
}

// Keep evidence from the exclusive copy's open descriptor. Even a short or
// failed copy can be tracked if exclusive creation succeeded; unlike a failed
// native transform, we have the original handle.
func finishPublicationPreparationCopy(output *os.File, writeErr error, record []func(fs.FileInfo) error) error {
	if len(record) == 0 {
		if err := errors.Join(writeErr, output.Close()); err != nil {
			_ = os.Remove(output.Name())
			return err
		}
		return nil
	}
	info, statErr := output.Stat()
	closeErr := output.Close()
	if statErr != nil || closeErr != nil {
		return errors.Join(writeErr, statErr, closeErr)
	}
	return errors.Join(writeErr, record[0](info))
}

func (files *preparedPublicationFiles) matchesCandidate(info fs.FileInfo) bool {
	return samePublicationCandidateMeasurement(files.candidate, info)
}

func (preparation PublicationSimplePreparation) modifyCandidate(ctx context.Context, filename string, edit func() error) (resultErr error) {
	files := preparation.preparedFiles
	if files == nil {
		return edit()
	}
	if filename != filepath.Join(files.work.absolute, files.candidateName) {
		return errors.New("unexpected publication preparation edit path")
	}
	if err := files.work.verify(ctx); err != nil {
		return err
	}
	mutation, ok := files.work.dir.(sourcefs.OutputMutation)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	held, err := mutation.OpenExistingRegular(ctx, files.candidateName)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, held.Close()) }()
	before, err := held.Stat(ctx)
	if err != nil || !files.matchesCandidate(before) {
		return errors.Join(err, errors.New("publication candidate changed before preparation edit"))
	}
	if editErr := edit(); editErr != nil {
		// A synchronous writer can fail after modifying tags in place.
		// Never infer ownership from a replacement seen at the path.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		after, statErr := held.Stat(cleanup)
		if statErr == nil {
			files.candidate = after
		}
		return errors.Join(editErr, statErr)
	}
	info, err := files.measure(ctx, filename)
	if err != nil {
		return err
	}
	files.candidate = info
	return nil
}

func (preparation PublicationSimplePreparation) removeCandidateForRebuild(ctx context.Context, filename string) error {
	files := preparation.preparedFiles
	if files == nil {
		return os.Remove(filename)
	}
	if filename != filepath.Join(files.work.absolute, files.candidateName) || files.candidate == nil {
		return errors.New("publication preparation rebuild candidate was not measured")
	}
	if err := files.remove(ctx, files.candidateName, files.candidate); err != nil {
		return err
	}
	files.candidate = nil
	return nil
}

func (files *preparedPublicationFiles) remove(ctx context.Context, name string, info fs.FileInfo) error {
	if err := files.work.verify(ctx); err != nil {
		return err
	}
	cleanup, ok := files.work.dir.(sourcefs.OutputCleanup)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	return cleanup.RemoveOwnedRegular(ctx, name, info)
}

func (files *preparedPublicationFiles) prune(ctx context.Context, keepCandidate bool) error {
	if err := files.work.verify(ctx); err != nil {
		return err
	}
	lease, err := files.work.lease.Stat(ctx)
	if err != nil {
		return err
	}
	named, _, err := observePublicationCandidate(ctx, files.work.dir, publicationStagingWriterLock, false)
	if err != nil || !samePublicationCandidateMeasurement(lease, named) || lease.Size() != 0 {
		return errors.Join(err, errors.New("publication preparation writer marker changed"))
	}
	reader, ok := files.work.dir.(sourcefs.OutputDirectoryLimitedReader)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	// Refuse a mixed workspace before deleting anything. Allow one entry
	// beyond marker, candidate and measured scratch to detect overflow.
	entries, err := reader.ReadDirLimit(ctx, len(files.scratch)+3)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		known := entry.Name == publicationStagingWriterLock || files.scratch[entry.Name] != nil ||
			(entry.Name == files.candidateName && files.candidate != nil)
		if !known || entry.Kind != sourcefs.KindRegular {
			return publicationWorkspaceCleanupError{reason: "unknown_contents"}
		}
	}
	var removeErr error
	remove := func(name string, info fs.FileInfo) {
		if err := files.remove(ctx, name, info); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removeErr = errors.Join(removeErr, fmt.Errorf("remove private publication preparation file: %w", err))
		}
	}
	for name, info := range files.scratch {
		remove(name, info)
	}
	keep := ""
	if keepCandidate {
		keep = files.candidateName
	} else if files.candidate != nil {
		remove(files.candidateName, files.candidate)
	}
	if removeErr != nil {
		return removeErr
	}
	found, err := publicationWorkspaceCleanupContents(ctx, reader, keep)
	if err == nil && keepCandidate && !found {
		return errors.New("publication preparation candidate is missing")
	}
	return err
}
