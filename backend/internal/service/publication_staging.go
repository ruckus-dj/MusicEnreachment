package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const (
	publicationStagingTechnicalDir = "analysis"
	publicationStagingDir          = ".publication-staging"
	publicationStagingWriterLock   = ".writer"
	publicationStagingQuotaLock    = ".quota"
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

// ErrPublicationStagingQuotaLocked distinguishes quota lock contention from exhausted capacity.
var ErrPublicationStagingQuotaLocked = errors.New("publication staging quota lock is held")

type publicationStagingStore interface {
	PublicationPreparedDirectories(context.Context) (map[string]bool, error)
}

type publicationStaging struct {
	root, analysis, dir sourcefs.OutputDirectory
	absolute            string
}

type publicationStagingCandidate struct {
	staging        *publicationStaging
	dir            sourcefs.OutputDirectory
	name, absolute string
	lease          sourcefs.RegularFile
	installLease   sourcefs.RegularFile
}

// Keep ambiguous writer locks alive even if River abandons the delivery. The
// native child lease also survives a backend crash until the child exits.
var retainedPublicationStagingLeases sync.Map

func retainPublicationStagingLease(lease sourcefs.RegularFile) {
	retainedPublicationStagingLeases.Store(lease, struct{}{})
}

func openPublicationStaging(ctx context.Context, root sourcefs.OutputDirectory, outputPath string, create bool) (_ *publicationStaging, resultErr error) {
	if err := root.Verify(ctx); err != nil {
		return nil, err
	}
	staging := &publicationStaging{
		root:     root,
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
	var err error
	staging.analysis, err = open(ctx, root, publicationStagingTechnicalDir)
	if err != nil {
		return nil, err
	}
	staging.dir, err = open(ctx, staging.analysis, publicationStagingDir)
	if err != nil {
		return nil, err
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
	if err := staging.root.VerifyChild(ctx, publicationStagingTechnicalDir); err != nil {
		return err
	}
	return staging.analysis.VerifyChild(ctx, publicationStagingDir)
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
	work := &publicationStagingCandidate{staging: staging, dir: dir, name: name, absolute: filepath.Join(staging.absolute, name)}
	if err := work.verify(ctx); err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return work, nil
}

func (work *publicationStagingCandidate) verify(ctx context.Context) error {
	if err := work.staging.verify(ctx); err != nil {
		return err
	}
	return work.staging.dir.VerifyChild(ctx, work.name)
}

func (executor *PublicationExecutor) allocatePreparedPublicationStaging(
	ctx context.Context,
	guard persistence.PublicationDeliveryGuard,
	store publicationStagingStore,
	root sourcefs.OutputDirectory,
	outputPath string,
) (*publicationStagingCandidate, error) {
	staging, err := openPublicationStaging(ctx, root, outputPath, true)
	if err != nil {
		return nil, err
	}
	work, err := staging.reservePrepared(ctx, store, func() (publicationWorkspaceRegistration, error) {
		return executor.registerPublicationWorkspace(ctx, guard, persistence.PublicationWorkspacePrepared, outputPath, "")
	})
	if err != nil {
		return nil, withPublicationBootstrapCleanup(err, stagingCleanupFailure(staging.close(), deliverydiagnostic.ActionCloseStaging))
	}
	return work, nil
}

func (staging *publicationStaging) reservePrepared(ctx context.Context, store publicationStagingStore, register func() (publicationWorkspaceRegistration, error)) (*publicationStagingCandidate, error) {
	if err := staging.verify(ctx); err != nil {
		return nil, err
	}
	lock, acquired, err := tools.TryPublicationStagingLeasePath(filepath.Join(staging.absolute, publicationStagingQuotaLock))
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, filedecision.WithKind(errors.Join(ErrPublicationStagingQuotaLocked, ErrPublicationStagingBusy, river.JobSnooze(time.Second)), filedecision.Wait)
	}
	return staging.reserveWithQuota(ctx, store, register, lock)
}

func (staging *publicationStaging) reserveWithQuota(ctx context.Context, store publicationStagingStore, register func() (publicationWorkspaceRegistration, error), quota io.Closer) (_ *publicationStagingCandidate, resultErr error) {
	defer func() {
		if quota != nil {
			resultErr = withPublicationBootstrapCleanup(resultErr, stagingCleanupFailure(quota.Close(), deliverydiagnostic.ActionCloseStaging))
		}
	}()
	count, reserved, err := staging.sweep(ctx, store)
	if err != nil {
		return nil, err
	}
	if count >= publicationStagingMaxDirs || reserved > publicationStagingByteBudget-publicationStagingReservation {
		return nil, filedecision.WithKind(errors.Join(ErrPublicationStagingBusy, river.JobSnooze(5*time.Second)), filedecision.Wait)
	}
	// Rejected reservations leave no row. Keep quota held across registration
	// and exclusive creation so the next reservation sees the new workspace.
	registration, err := register()
	if err != nil {
		return nil, err
	}
	if !validPublicationStagingName(registration.name()) {
		return nil, errors.New("publication staging directory name is invalid")
	}
	boot := publicationWorkspaceBootstrap{
		parent:       staging.dir,
		verifyParent: staging.verify,
		name:         registration.name(),
		registration: registration,
	}
	defer boot.rollbackOnError(ctx, &resultErr)
	if err := boot.create(ctx, "", publicationWorkspaceCreator{sourcefs.CreateOwnedDirectory, sourcefs.CreateOwnedRegular}); err != nil {
		return nil, err
	}
	// Deal with a failed quota close before returning work. Bootstrap still
	// owns the directory and its writer lease and can undo the allocation.
	err = quota.Close()
	quota = nil
	if err != nil {
		return nil, fmt.Errorf("close publication staging quota lease: %w", err)
	}
	return &publicationStagingCandidate{
		staging:  staging,
		dir:      boot.dir,
		name:     boot.name,
		absolute: filepath.Join(staging.absolute, boot.name),
		lease:    boot.lease,
	}, nil
}

// SweepPublicationStaging accounts for work in the live staging tree.
// A scan alone cannot authorize deletion.
func (executor *PublicationExecutor) SweepPublicationStaging(ctx context.Context) (resultErr error) {
	store, ok := executor.repository.(publicationStagingStore)
	if !ok {
		return errors.New("publication staging repository is unavailable")
	}
	outputPath, configured, err := executor.registry.GetOutputDirectory(ctx)
	if err == nil && configured {
		err = sweepPublicationStagingAt(ctx, store, outputPath)
	}
	return err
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
	lock, err := tools.TryExistingPublicationStagingLease(ctx, staging.dir, publicationStagingQuotaLock)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || lock == nil {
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
	var ready map[string]bool
	for _, entry := range entries {
		if !validPublicationStagingName(entry.Name) {
			continue
		}
		if count == 0 {
			ready, err = store.PublicationPreparedDirectories(ctx)
			if err != nil {
				return 0, 0, err
			}
		}
		count++
		size := int64(publicationStagingReservation)
		if ready[entry.Name] && entry.Kind == sourcefs.KindDir {
			// Charge the smaller bound only after the writer has handed off.
			size, err = staging.measureReservedCandidate(ctx, entry.Name)
			if err != nil {
				return 0, 0, err
			}
		}
		reserved += size
	}
	return count, reserved, nil
}

func (staging *publicationStaging) measureReservedCandidate(ctx context.Context, name string) (int64, error) {
	work, err := staging.openCandidate(ctx, name)
	if errors.Is(err, fs.ErrNotExist) {
		return publicationStagingReservation, nil
	}
	if err != nil {
		return 0, err
	}
	lease, err := tools.TryExistingPublicationStagingLease(ctx, work.dir, publicationStagingWriterLock)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	err = errors.Join(err, work.dir.Close())
	if lease == nil {
		return publicationStagingReservation, err
	}
	return publicationStagingFinalBytes, errors.Join(err, lease.Close())
}

func (work *publicationStagingCandidate) removeEmpty(ctx context.Context) error {
	if err := work.verify(ctx); err != nil {
		return err
	}
	cleanup, ok := work.staging.dir.(sourcefs.OutputCleanup)
	if !ok {
		return errors.New("native publication staging cleanup is unavailable")
	}
	return cleanup.RemoveEmptyChildDir(ctx, work.name)
}

func (work *publicationStagingCandidate) readFiles(ctx context.Context) ([]sourcefs.Entry, error) {
	reader, ok := work.dir.(sourcefs.OutputDirectoryReader)
	if !ok {
		return nil, errors.New("native publication staging enumeration is unavailable")
	}
	return reader.ReadDir(ctx)
}

func (work *publicationStagingCandidate) removeMeasuredFiles(ctx context.Context, measured map[string]fs.FileInfo, keep ...string) error {
	if err := work.verify(ctx); err != nil {
		return err
	}
	cleanup, ok := work.dir.(sourcefs.OutputCleanup)
	if !ok {
		return errors.New("native publication staging cleanup is unavailable")
	}
	files, err := work.readFiles(ctx)
	if err != nil {
		return err
	}
	for _, entry := range files {
		if entry.Kind != sourcefs.KindRegular {
			return errors.New("unexpected contents in publication staging directory")
		}
		if slices.Contains(keep, entry.Name) {
			continue
		}
		if measured[entry.Name] == nil {
			return errors.New("unexpected contents in publication staging directory")
		}
	}
	for name, info := range measured {
		if err := cleanup.RemoveOwnedRegular(ctx, name, info); err != nil {
			return fmt.Errorf("remove private publication staging file: %w", err)
		}
	}
	return nil
}
