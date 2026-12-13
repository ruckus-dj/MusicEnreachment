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
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type obsoleteOutputCleanupRepository interface {
	publicationFileKeyReader
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	ReadObsoletePublicationOutputCleanup(context.Context, uuid.UUID) (*persistence.ObsoletePublicationOutputCleanup, error)
	ExecuteObsoletePublicationOutputCleanup(context.Context, uuid.UUID, int, int64, func(context.Context, persistence.ObsoletePublicationOutputCleanup) error) (bool, error)
}

type obsoleteOutputCleanupSettings interface {
	ReadRuntimeSettings(context.Context) (settings.RuntimeSettings, error)
}

// ObsoletePublicationOutputCleanupRunner executes one ID-only cleanup delivery.
type ObsoletePublicationOutputCleanupRunner struct {
	repository  obsoleteOutputCleanupRepository
	settings    obsoleteOutputCleanupSettings
	coordinator *publication.Coordinator
	opener      sourcefs.OutputOpener
}

func NewObsoletePublicationOutputCleanupRunner(repository obsoleteOutputCleanupRepository, runtimeSettings obsoleteOutputCleanupSettings, coordinator *publication.Coordinator, opener sourcefs.OutputOpener) *ObsoletePublicationOutputCleanupRunner {
	if opener == nil {
		opener = sourcefs.NewOutputOpener()
	}
	return &ObsoletePublicationOutputCleanupRunner{repository: repository, settings: runtimeSettings, coordinator: coordinator, opener: opener}
}

func (runner *ObsoletePublicationOutputCleanupRunner) Execute(ctx context.Context, operationID uuid.UUID, riverJobID int64) (resultErr error) {
	if runner == nil || runner.repository == nil || runner.settings == nil || runner.coordinator == nil || runner.opener == nil {
		return errors.New("obsolete publication output cleanup is unavailable")
	}
	if ctx == nil || operationID == uuid.Nil || riverJobID < 1 {
		return errors.New("obsolete publication output cleanup identity is invalid")
	}
	release, err := runner.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Shared}})
	if err != nil {
		return err
	}
	defer release()
	operation, err := runner.repository.GetOperation(ctx, operationID)
	if err != nil {
		return fmt.Errorf("read obsolete publication output cleanup operation: %w", err)
	}
	if operation == nil || operation.Kind != persistence.ObsoletePublicationOutputCleanupOperationKind || operation.State != "queued" && operation.State != "running" {
		return nil
	}
	runtime, err := runner.settings.ReadRuntimeSettings(ctx)
	if err != nil {
		return fmt.Errorf("read output settings: %w", err)
	}
	authority, err := runner.repository.ReadObsoletePublicationOutputCleanup(ctx, operationID)
	if err != nil || authority == nil {
		return err
	}
	resources, err := registeredPublicationWriterResources(ctx, runner.repository, authority.Epoch, authority.PositionID, authority.Generation, authority.RelativePath)
	if err != nil {
		// Another delivery can finish between these read-only lookups.
		current, readErr := runner.repository.ReadObsoletePublicationOutputCleanup(ctx, operationID)
		if readErr == nil && current == nil {
			return nil
		}
		return err
	}
	unlock, err := runner.coordinator.Acquire(ctx, resources)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = runner.repository.ExecuteObsoletePublicationOutputCleanup(ctx, operationID, operation.Attempt, riverJobID, func(ctx context.Context, current persistence.ObsoletePublicationOutputCleanup) error {
		if current.Epoch != authority.Epoch || current.PositionID != authority.PositionID || current.Generation != authority.Generation ||
			current.RelativePath != authority.RelativePath || current.NamespaceClaimID != authority.NamespaceClaimID {
			return persistence.ErrPublicationAdmissionConflict
		}
		return runner.remove(ctx, current, runtime.OutputDirectory)
	})
	if err == nil || ctx.Err() != nil {
		return err
	}
	current, readErr := runner.repository.GetOperation(ctx, operationID)
	if readErr == nil && current != nil && current.State == "failed" {
		return nil
	}
	return fmt.Errorf("execute obsolete publication output cleanup: %w", err)
}

func (runner *ObsoletePublicationOutputCleanupRunner) remove(ctx context.Context, authority persistence.ObsoletePublicationOutputCleanup, outputDirectory string) error {
	if authority.ModifiedAt.IsZero() {
		return errors.New("output authority is missing mtime")
	}
	return removeRegisteredOutput(ctx, runner.opener, outputDirectory, authority.RelativePath, authority.NativePath, authority.FileSize, authority.ModifiedAt.UnixMicro())
}

// removeRegisteredOutput checks a caller-authorized file version under the
// expected path. Directory IDs and file handles below are current-process
// guards against path swaps, not part of the frozen authority.
func removeRegisteredOutput(ctx context.Context, opener sourcefs.OutputOpener, outputDirectory, relativePath, nativePath string, size, mtime int64) (resultErr error) {
	rootPath := filepath.Clean(outputDirectory)
	if !filepath.IsAbs(rootPath) || !persistencePathPortable(relativePath) ||
		nativePath != filepath.Join(rootPath, filepath.FromSlash(relativePath)) || size < 0 {
		return persistence.ErrRegisteredOutputPathChanged
	}
	root, err := opener.OpenRoot(ctx, rootPath)
	if err != nil {
		return fmt.Errorf("open output root: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	if err := root.Verify(ctx); err != nil {
		return err
	}
	components := strings.Split(relativePath, "/")
	parent := root
	opened := []sourcefs.OutputDirectory{}
	type pinnedChild struct {
		name     string
		identity sourcefs.DirectoryIdentity
	}
	chain := make([]pinnedChild, 0, len(components)-1)
	defer func() {
		for i := len(opened) - 1; i >= 0; i-- {
			resultErr = errors.Join(resultErr, opened[i].Close())
		}
	}()
	traversal, ok := root.(sourcefs.OutputDirectoryTraversal)
	if !ok {
		return errors.New("output filesystem does not support safe traversal")
	}
	for _, component := range components[:len(components)-1] {
		child, openErr := traversal.OpenExistingDir(ctx, component)
		if openErr != nil {
			return fmt.Errorf("open output parent: %w", openErr)
		}
		opened = append(opened, child)
		childIdentity, identityErr := child.Identity(ctx)
		if identityErr != nil {
			return identityErr
		}
		if err := parent.VerifyChild(ctx, component, childIdentity); err != nil {
			return err
		}
		chain = append(chain, pinnedChild{name: component, identity: childIdentity})
		parent = child
		traversal, ok = child.(sourcefs.OutputDirectoryTraversal)
		if !ok {
			return errors.New("output filesystem does not support safe traversal")
		}
	}
	parentIdentity, err := parent.Identity(ctx)
	if err != nil {
		return err
	}
	verifyNamespace := func() error {
		if err := root.Verify(ctx); err != nil {
			return err
		}
		ancestor := root
		for index, child := range chain {
			if err := ancestor.VerifyChild(ctx, child.name, child.identity); err != nil {
				return err
			}
			ancestor = opened[index]
		}
		return nil
	}
	if err := verifyNamespace(); err != nil {
		return err
	}
	mutation, ok := parent.(sourcefs.OutputMutation)
	if !ok {
		return errors.New("output filesystem does not support safe removal")
	}
	leaf := components[len(components)-1]
	file, err := mutation.OpenExistingRegular(ctx, leaf)
	if errors.Is(err, fs.ErrNotExist) {
		if verifyErr := verifyNamespace(); verifyErr != nil {
			return verifyErr
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("open obsolete output: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	if err := verifyNamespace(); err != nil {
		return err
	}
	cleanup, ok := parent.(sourcefs.OutputCleanup)
	if !ok {
		return errors.New("output filesystem does not support safe removal")
	}
	info, err := file.Stat(ctx)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !fileversion.Same(info.Size(), info.ModTime(), size, time.UnixMicro(mtime)) {
		return persistence.ErrRegisteredOutputChanged
	}
	return cleanup.RemoveOwnedRegular(ctx, leaf, parentIdentity, info)
}
