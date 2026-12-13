package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
)

type publicationWorkspaceCreator struct {
	directory func(context.Context, sourcefs.OutputDirectory, string) (sourcefs.OutputDirectory, sourcefs.CreationOutcome, error)
	regular   func(context.Context, sourcefs.OutputDirectory, string) (sourcefs.OutputFile, sourcefs.CreationOutcome, error)
}

// Bootstrap owns only the two exclusive creates, before any work is handed to
// a command or installer. A registration or a pathname is not local proof.
type publicationWorkspaceBootstrap struct {
	parent       sourcefs.OutputDirectory
	verifyParent func(context.Context) error
	name         string
	registration publicationWorkspaceRegistration

	dir                   sourcefs.OutputDirectory
	marker                sourcefs.OutputFile
	witness, lease        sourcefs.RegularFile
	dirOwned, markerOwned bool
	markerVersion         fileversion.Stamp
	leaseBusy             bool
	namespaceChanged      bool
}

func (boot *publicationWorkspaceBootstrap) create(ctx context.Context, contents string, creator publicationWorkspaceCreator) (resultErr error) {
	defer func() {
		boot.namespaceChanged = errors.Is(resultErr, sourcefs.ErrRegisteredArtifactChanged) ||
			errors.Is(resultErr, sourcefs.ErrLink) || errors.Is(resultErr, sourcefs.ErrNotRegular) ||
			errors.Is(resultErr, sourcefs.ErrNotDirectory) || errors.Is(resultErr, fs.ErrNotExist)
	}()
	var outcome sourcefs.CreationOutcome
	var err error
	boot.dir, outcome, err = creator.directory(ctx, boot.parent, boot.name)
	boot.dirOwned = outcome == sourcefs.CreationCreated && boot.dir != nil
	if err != nil || !boot.dirOwned {
		return stagingFailure(bootstrapCreationError("create private publication staging", err),
			deliverydiagnostic.ActionCreateStagingDirectory, deliverydiagnostic.RolePublicationStaging)
	}
	if err := boot.verifyDirectory(ctx); err != nil {
		return err
	}
	reg := boot.registration
	if reg.repository != nil {
		if err := reg.repository.ConfirmPublicationWorkspaceDirectory(ctx, reg.guard, reg.kind, reg.workspace); err != nil {
			return fmt.Errorf("confirm publication workspace directory: %w", err)
		}
	}
	boot.marker, outcome, err = creator.regular(ctx, boot.dir, publicationStagingWriterLock)
	boot.markerOwned = outcome == sourcefs.CreationCreated && boot.marker != nil
	if err != nil || !boot.markerOwned {
		return stagingFailure(bootstrapCreationError("create publication staging writer marker", err),
			deliverydiagnostic.ActionCreateWriterMarker, deliverydiagnostic.RoleWriterMarker)
	}
	if err := boot.initializeMarker(ctx, contents); err != nil {
		return fmt.Errorf("initialize publication staging writer marker: %w", err)
	}
	if reg.repository != nil {
		if err := boot.verifyDirectory(ctx); err != nil {
			return err
		}
		if err := boot.verifyNamedMarker(ctx); err != nil {
			return err
		}
		if err := reg.repository.ConfirmPublicationWorkspaceMarker(ctx, reg.guard, reg.kind, reg.workspace, boot.markerVersion); err != nil {
			return fmt.Errorf("confirm publication workspace marker: %w", err)
		}
	}
	if err := boot.acquireLease(ctx); err != nil {
		return stagingFailure(err, deliverydiagnostic.ActionAcquireWriterMarker, deliverydiagnostic.RoleWriterMarker)
	}
	if err := boot.verifyDirectory(ctx); err != nil {
		return err
	}
	return boot.verifyNamedMarker(ctx)
}

func (boot *publicationWorkspaceBootstrap) verifyNamedMarker(ctx context.Context) error {
	named, err := boot.openNamedMarker(ctx, boot.markerVersion)
	if err != nil {
		return err
	}
	return named.Close()
}

func bootstrapCreationError(action string, err error) error {
	if err == nil {
		err = errors.New("exclusive create did not return an owned handle")
	}
	return fmt.Errorf("%s: %w", action, err)
}

func (boot *publicationWorkspaceBootstrap) initializeMarker(ctx context.Context, contents string) error {
	err := boot.writeMarker(ctx, contents)
	return stagingFailure(err, deliverydiagnostic.ActionInitializeWriterMarker, deliverydiagnostic.RoleWriterMarker)
}

func (boot *publicationWorkspaceBootstrap) writeMarker(ctx context.Context, contents string) error {
	if contents != "" {
		n, err := boot.marker.Write(ctx, []byte(contents))
		if err != nil {
			return err
		}
		if n != len(contents) {
			return io.ErrShortWrite
		}
	}
	if err := boot.marker.Sync(ctx); err != nil {
		return err
	}
	info, err := boot.marker.Stat(ctx)
	if err != nil {
		return err
	}
	before, ok := fileversion.Observe(info)
	if !ok {
		return errSimplePublicationVersionUnavailable
	}
	// Verify the named version before closing the writer. Keep that read
	// handle to measure the final mtime, which can settle at close on Windows.
	witness, err := boot.openNamedMarker(ctx, before)
	if err != nil {
		return err
	}
	boot.witness = witness
	err = boot.marker.Close()
	boot.marker = nil
	if err != nil {
		return stagingCleanupFailure(err, deliverydiagnostic.ActionCloseWriterMarker)
	}
	info, err = witness.Stat(ctx)
	if err != nil {
		return err
	}
	after, ok := fileversion.Observe(info)
	if !ok {
		return errSimplePublicationVersionUnavailable
	}
	if before.SizeBytes != after.SizeBytes {
		return sourcefs.ErrRegisteredArtifactChanged
	}
	boot.markerVersion = after
	return nil
}

func (boot *publicationWorkspaceBootstrap) acquireLease(ctx context.Context) error {
	lease, err := tools.TryExistingPublicationStagingLease(ctx, boot.dir, publicationStagingWriterLock)
	boot.lease = lease
	if err != nil {
		boot.leaseBusy = errors.Is(err, errSimplePublicationStagingBusy)
		return err
	}
	if lease == nil {
		boot.leaseBusy = true
		return errSimplePublicationStagingBusy
	}
	info, err := lease.Stat(ctx)
	if err != nil {
		return err
	}
	if !boot.markerVersion.Matches(info) {
		return fmt.Errorf("publication staging writer marker changed before lease acquisition: %w", sourcefs.ErrRegisteredArtifactChanged)
	}
	// The lease now pins the checked marker version.
	err = boot.witness.Close()
	boot.witness = nil
	if err != nil {
		return stagingCleanupFailure(err, deliverydiagnostic.ActionCloseWriterMarker)
	}
	return nil
}

func (boot *publicationWorkspaceBootstrap) verifyDirectory(ctx context.Context) error {
	if err := boot.verifyParent(ctx); err != nil {
		return err
	}
	current, err := openExistingPublicationStagingDir(ctx, boot.parent, boot.name)
	if err != nil {
		return err
	}
	// Creation authority comes from the exclusive mkdir under the approved
	// single-writer rule. A fresh no-follow typed open only checks the path.
	return current.Close()
}

func (boot *publicationWorkspaceBootstrap) openNamedMarker(ctx context.Context, expected fileversion.Stamp) (sourcefs.RegularFile, error) {
	mutation, ok := boot.dir.(sourcefs.OutputMutation)
	if !ok {
		return nil, sourcefs.ErrUnsupported
	}
	named, err := mutation.OpenExistingRegular(ctx, publicationStagingWriterLock)
	if err != nil {
		return nil, err
	}
	info, err := named.Stat(ctx)
	if err == nil && !expected.Matches(info) {
		err = sourcefs.ErrRegisteredArtifactChanged
	}
	if err != nil {
		return nil, errors.Join(err, named.Close())
	}
	return named, nil
}

func (boot *publicationWorkspaceBootstrap) rollbackOnError(ctx context.Context, resultErr *error) {
	if *resultErr == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	cleanupErr := boot.rollback(ctx)
	// Closing our handles on a busy or changed path is not a successful removal.
	if cleanupErr == nil && !boot.leaseBusy && !boot.namespaceChanged {
		cleanupErr = retireAbsentPublicationWorkspaceBootstrap(ctx, boot.registration)
	}
	*resultErr = withPublicationBootstrapCleanup(*resultErr, cleanupErr)
}

func withPublicationBootstrapCleanup(err, additional error) error {
	if additional == nil {
		return err
	}
	primary, cleanup := deliverydiagnostic.SplitCleanup(err)
	return deliverydiagnostic.WithCleanup(primary, errors.Join(cleanup, additional))
}

func (boot *publicationWorkspaceBootstrap) rollback(ctx context.Context) (resultErr error) {
	defer func() {
		if boot.dir != nil {
			resultErr = errors.Join(resultErr, stagingCleanupFailure(boot.dir.Close(), deliverydiagnostic.ActionCloseStaging))
		}
	}()
	canRemove := boot.dirOwned && !boot.leaseBusy && !boot.namespaceChanged
	// If marker creation is unproven, never touch the marker. At most try
	// removing the separately proven directory, which must be empty.
	var removeErr error
	if canRemove {
		removeErr = boot.verifyDirectory(ctx)
	}
	if canRemove && removeErr == nil && boot.markerOwned {
		removeErr = boot.removeMarker(ctx)
	}
	closeErr := boot.closeMarkerHandles()
	if canRemove && removeErr == nil {
		removeErr = boot.verifyDirectory(ctx)
		if removeErr == nil {
			if cleanup, ok := boot.parent.(sourcefs.OutputCleanup); ok {
				removeErr = cleanup.RemoveEmptyChildDir(ctx, boot.name)
			} else {
				removeErr = sourcefs.ErrUnsupported
			}
		}
	}
	return errors.Join(stagingCleanupFailure(removeErr, deliverydiagnostic.ActionRemoveStaging), closeErr)
}

func (boot *publicationWorkspaceBootstrap) removeMarker(ctx context.Context) error {
	var info fs.FileInfo
	var err error
	switch {
	case boot.marker != nil:
		info, err = boot.marker.Stat(ctx)
	case boot.witness != nil:
		info, err = boot.witness.Stat(ctx)
	default:
		info, err = boot.lease.Stat(ctx) // witness was closed only after the lease matched its version
	}
	if err != nil {
		return err
	}
	observed, ok := fileversion.Observe(info)
	if !ok {
		return errSimplePublicationVersionUnavailable
	}
	if boot.markerVersion.Valid() && !boot.markerVersion.Matches(info) {
		return sourcefs.ErrRegisteredArtifactChanged
	}
	cleanup, ok := boot.dir.(sourcefs.OutputCleanup)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	named, err := boot.openNamedMarker(ctx, observed)
	if err != nil {
		return err
	}
	return errors.Join(cleanup.RemoveOwnedRegular(ctx, publicationStagingWriterLock, info), named.Close())
}

func (boot *publicationWorkspaceBootstrap) closeMarkerHandles() error {
	var err error
	if boot.marker != nil {
		err = boot.marker.Close()
	}
	if boot.witness != nil {
		err = errors.Join(err, boot.witness.Close())
	}
	if boot.lease != nil {
		err = errors.Join(err, boot.lease.Close())
	}
	return stagingCleanupFailure(err, deliverydiagnostic.ActionCloseWriterMarker)
}
