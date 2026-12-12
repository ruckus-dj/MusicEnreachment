package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
)

const (
	publicationStagingTechnicalDir = "analysis"
	publicationStagingDir          = ".publication-staging"
	publicationStagingWriterLock   = ".writer"
	publicationStagingQuotaLock    = ".quota"
	publicationStagingWitness      = ".candidate-identity"
	publicationStagingMaxDirs      = 16
	publicationStagingAudioBytes   = 512 << 20
	publicationStagingFinalBytes   = publicationStagingAudioBytes + 64<<20
	// Reserve for the source snapshot, encoded file, cover fallback copy,
	// and native metadata writer scratch. Ready directories retain only the
	// final artifact and the lease marker.
	publicationStagingReservation = 3 << 30
	publicationStagingByteBudget  = 32 << 30
)

// ErrPublicationStagingBusy covers only a held staging lease or filled quota.
var ErrPublicationStagingBusy = errors.New("publication staging capacity is occupied")

type publicationStagingStore interface {
	HasPublicationPreparedCandidate(context.Context, string) (bool, error)
}

type publicationStaging struct {
	root, analysis, dir                 sourcefs.OutputDirectory
	rootIdentity, analysisID, stagingID sourcefs.DirectoryIdentity
	absolute                            string
}

type publicationStagingCandidate struct {
	staging        *publicationStaging
	dir            sourcefs.OutputDirectory
	identity       sourcefs.DirectoryIdentity
	name, absolute string
	lease          *os.File
}

// Keep ambiguous writer locks alive even if River abandons the delivery. The
// native child lease also survives a backend crash until the child exits.
var retainedPublicationStagingLeases sync.Map

func retainPublicationStagingLease(lease *os.File) {
	retainedPublicationStagingLeases.Store(lease, struct{}{})
}

func openPublicationStaging(ctx context.Context, root sourcefs.OutputDirectory, outputPath string, create bool) (_ *publicationStaging, resultErr error) {
	rootID, err := root.Identity(ctx)
	if err != nil {
		return nil, err
	}
	staging := &publicationStaging{
		root: root, rootIdentity: rootID,
		absolute: filepath.Join(outputPath, publicationStagingTechnicalDir, publicationStagingDir),
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, staging.close())
		}
	}()
	open := openExistingPublicationStagingDir
	if create {
		open = func(ctx context.Context, parent sourcefs.OutputDirectory, name string) (sourcefs.OutputDirectory, error) {
			return parent.OpenOrCreateDir(ctx, name)
		}
	}
	staging.analysis, err = open(ctx, root, publicationStagingTechnicalDir)
	if err != nil {
		return nil, err
	}
	staging.analysisID, err = staging.analysis.Identity(ctx)
	if err != nil {
		return nil, err
	}
	staging.dir, err = open(ctx, staging.analysis, publicationStagingDir)
	if err != nil {
		return nil, err
	}
	staging.stagingID, err = staging.dir.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if staging.stagingID.Volume != rootID.Volume || staging.stagingID.Platform != rootID.Platform {
		return nil, errors.New("publication staging must share the output filesystem")
	}
	if err := staging.verify(ctx); err != nil {
		return nil, err
	}
	return staging, nil
}

func openExistingPublicationStagingDir(ctx context.Context, parent sourcefs.OutputDirectory, name string) (sourcefs.OutputDirectory, error) {
	traversal, ok := parent.(sourcefs.OutputDirectoryTraversal)
	if !ok {
		return nil, errors.New("native publication staging traversal is unavailable")
	}
	return traversal.OpenExistingDir(ctx, name)
}

func (staging *publicationStaging) verify(ctx context.Context) error {
	if err := staging.root.Verify(ctx); err != nil {
		return err
	}
	if err := staging.root.VerifyChild(ctx, publicationStagingTechnicalDir, staging.analysisID); err != nil {
		return err
	}
	return staging.analysis.VerifyChild(ctx, publicationStagingDir, staging.stagingID)
}

func (staging *publicationStaging) close() error {
	var err error
	if staging.dir != nil {
		err = staging.dir.Close()
	}
	if staging.analysis != nil {
		err = errors.Join(err, staging.analysis.Close())
	}
	return err
}

func validPublicationStagingName(name string) bool {
	id, err := uuid.Parse(name)
	return err == nil && id != uuid.Nil && id.String() == name
}

func (staging *publicationStaging) openCandidate(ctx context.Context, name string) (*publicationStagingCandidate, error) {
	if !validPublicationStagingName(name) {
		return nil, errors.New("publication staging directory name is invalid")
	}
	dir, err := openExistingPublicationStagingDir(ctx, staging.dir, name)
	if err != nil {
		return nil, err
	}
	return staging.candidate(ctx, dir, name)
}

func (staging *publicationStaging) candidate(ctx context.Context, dir sourcefs.OutputDirectory, name string) (*publicationStagingCandidate, error) {
	identity, err := dir.Identity(ctx)
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	if identity.Volume != staging.stagingID.Volume || identity.Platform != staging.stagingID.Platform {
		return nil, errors.Join(errors.New("publication candidate is not on the staging filesystem"), dir.Close())
	}
	return &publicationStagingCandidate{staging: staging, dir: dir, identity: identity, name: name, absolute: filepath.Join(staging.absolute, name)}, nil
}

func (work *publicationStagingCandidate) verify(ctx context.Context) error {
	if err := work.staging.verify(ctx); err != nil {
		return err
	}
	return work.staging.dir.VerifyChild(ctx, work.name, work.identity)
}

func (staging *publicationStaging) reserve(ctx context.Context, store publicationStagingStore) (_ *publicationStagingCandidate, resultErr error) {
	lock, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(staging.absolute, publicationStagingQuotaLock))
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, errors.Join(ErrPublicationStagingBusy, river.JobSnooze(time.Second))
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	count, reserved, err := staging.sweep(ctx, store)
	if err != nil {
		return nil, err
	}
	if count >= publicationStagingMaxDirs || reserved > publicationStagingByteBudget-publicationStagingReservation {
		return nil, errors.Join(ErrPublicationStagingBusy, river.JobSnooze(5*time.Second))
	}
	name := uuid.NewString()
	dir, err := staging.dir.CreateDirExclusive(ctx, name)
	if err != nil {
		return nil, err
	}
	work, err := staging.candidate(ctx, dir, name)
	if err != nil {
		return nil, err
	}
	if err := work.verify(ctx); err != nil {
		return nil, errors.Join(err, work.dir.Close())
	}
	work.lease, acquired, err = tools.TryPublicationStagingLeasePath(filepath.Join(work.absolute, publicationStagingWriterLock))
	if err != nil || !acquired {
		return nil, errors.Join(err, work.dir.Close(), errors.New("cannot establish publication staging writer lease"))
	}
	return work, nil
}

// SweepPublicationStaging removes only unreferenced private work whose writer
// lease can be acquired. It is also run on demand before reserving space.
func (executor *PublicationExecutor) SweepPublicationStaging(ctx context.Context) (resultErr error) {
	store, ok := executor.repository.(publicationStagingStore)
	if !ok {
		return errors.New("publication staging repository is unavailable")
	}
	outputPath, configured, err := executor.registry.GetOutputDirectory(ctx)
	if err == nil && configured {
		err = sweepPublicationStagingAt(ctx, store, outputPath)
	}
	return errors.Join(err, sweepRetiredPublicationStaging(ctx, executor.repository))
}

func sweepPublicationStagingAt(ctx context.Context, store publicationStagingStore, outputPath string) (resultErr error) {
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, outputPath)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	staging, err := openPublicationStaging(ctx, root, outputPath, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, staging.close()) }()
	lock, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(staging.absolute, publicationStagingQuotaLock))
	if err != nil || !acquired {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	_, _, err = staging.sweep(ctx, store)
	return err
}

func (staging *publicationStaging) sweep(ctx context.Context, store publicationStagingStore) (int, int64, error) {
	if err := staging.verify(ctx); err != nil {
		return 0, 0, err
	}
	reader, ok := staging.dir.(sourcefs.OutputDirectoryReader)
	if !ok {
		return 0, 0, errors.New("native publication staging enumeration is unavailable")
	}
	entries, err := reader.ReadDir(ctx)
	if err != nil {
		return 0, 0, err
	}
	var count int
	var reserved int64
	for _, entry := range entries {
		if !validPublicationStagingName(entry.Name) {
			continue
		}
		work, err := staging.openCandidate(ctx, entry.Name)
		if err != nil {
			return 0, 0, err
		}
		size, retained, err := work.sweep(ctx, store)
		if err := errors.Join(err, work.dir.Close()); err != nil {
			return 0, 0, err
		}
		if retained {
			count++
			reserved += size
		}
	}
	return count, reserved, nil
}

func (work *publicationStagingCandidate) sweep(ctx context.Context, store publicationStagingStore) (_ int64, _ bool, resultErr error) {
	if err := work.verify(ctx); err != nil {
		return 0, false, err
	}
	files, err := work.readFiles(ctx)
	if err != nil {
		return 0, false, err
	}
	if !slices.ContainsFunc(files, func(entry sourcefs.Entry) bool { return entry.Name == publicationStagingWriterLock }) {
		// A crash can happen between mkdir and taking the writer lease. Such a
		// directory is empty. Do not invent a lease for an unrelated directory
		// containing data just because its name happens to be a UUID.
		if len(files) == 0 {
			referenced, err := store.HasPublicationPreparedCandidate(ctx, work.name)
			if err != nil || referenced {
				return publicationStagingReservation, true, err
			}
			return 0, false, work.removeEmpty(ctx)
		}
		return publicationStagingReservation, true, nil
	}
	lease, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(work.absolute, publicationStagingWriterLock))
	if err != nil {
		return 0, false, err
	}
	if !acquired {
		return publicationStagingReservation, true, nil
	}
	defer func() {
		if lease != nil {
			resultErr = errors.Join(resultErr, lease.Close())
		}
	}()
	referenced, err := store.HasPublicationPreparedCandidate(ctx, work.name)
	if err != nil {
		return 0, false, err
	}
	if referenced {
		// Its publisher released the writer lease only after committing the
		// validated receipt and clearing scratch. Charge the upper bound.
		return publicationStagingFinalBytes, true, nil
	}
	if err := work.removeFilesExcept(ctx, publicationStagingWriterLock); err != nil {
		return 0, false, err
	}
	// Still under the global quota lock, with no possible next writer for
	// this UUID. Close the lease first for Windows delete semantics.
	closeErr := lease.Close()
	lease = nil
	if closeErr != nil {
		return 0, false, closeErr
	}
	if err := work.removeFilesExcept(ctx); err != nil {
		return 0, false, err
	}
	return 0, false, work.removeEmpty(ctx)
}

func (work *publicationStagingCandidate) removeEmpty(ctx context.Context) error {
	cleanup, ok := work.staging.dir.(sourcefs.OutputCleanup)
	if !ok {
		return errors.New("native publication staging cleanup is unavailable")
	}
	return cleanup.RemoveEmptyChildDir(ctx, work.name, work.staging.stagingID, work.identity)
}

func (work *publicationStagingCandidate) readFiles(ctx context.Context) ([]sourcefs.Entry, error) {
	reader, ok := work.dir.(sourcefs.OutputDirectoryReader)
	if !ok {
		return nil, errors.New("native publication staging enumeration is unavailable")
	}
	return reader.ReadDir(ctx)
}

func (work *publicationStagingCandidate) removeFilesExcept(ctx context.Context, keep ...string) error {
	if err := work.verify(ctx); err != nil {
		return err
	}
	cleanup, cleanable := work.dir.(sourcefs.OutputCleanup)
	mutation, openable := work.dir.(sourcefs.OutputMutation)
	if !cleanable || !openable {
		return errors.New("native publication staging cleanup is unavailable")
	}
	files, err := work.readFiles(ctx)
	if err != nil {
		return err
	}
	for _, entry := range files {
		if slices.Contains(keep, entry.Name) {
			continue
		}
		file, err := mutation.OpenExistingRegular(ctx, entry.Name)
		if err != nil {
			return fmt.Errorf("open private publication staging file for cleanup: %w", err)
		}
		info, err := file.Stat(ctx)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		if err := cleanup.RemoveOwnedRegular(ctx, entry.Name, work.identity, info); err != nil {
			return fmt.Errorf("remove private publication staging file: %w", err)
		}
	}
	return nil
}
