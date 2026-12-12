package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
)

const simplePublicationStagingPrefix = ".publication-delivery-"

var errSimplePublicationStagingBusy = errors.New("publication delivery staging lease is held")

// The directory is relative to the reserved target's parent, never an
// independently resolved path. The reclaimable native object is the lease,
// not the directory name (which another process could reuse).
type simplePublicationStagingLocator struct {
	DirectoryName string
	LeaseWitness  sourcefs.StagedFileWitness
}

type simplePublicationStaging struct {
	root, parent, dir sourcefs.OutputDirectory
	chain             []recoveryDirectory
	parentID, dirID   sourcefs.DirectoryIdentity
	absolute          string
	locator           simplePublicationStagingLocator
	lease             sourcefs.RegularFile
	leaseInfo         fs.FileInfo
	created           bool
}

func createSimplePublicationStaging(ctx context.Context, root sourcefs.OutputDirectory, outputRoot, targetRelative string) (_ *simplePublicationStaging, resultErr error) {
	work, err := pinSimplePublicationStagingParent(ctx, root, outputRoot, targetRelative, simplePublicationStagingLocator{
		DirectoryName: simplePublicationStagingPrefix + uuid.NewString(),
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = deliverydiagnostic.WithCleanup(resultErr, stagingCleanupFailure(work.close(), deliverydiagnostic.ActionCloseStaging))
		}
	}()
	creator, ok := work.parent.(sourcefs.OutputDirectoryModeCreator)
	if !ok {
		return nil, sourcefs.ErrUnsupported
	}
	work.dir, err = creator.CreateDirExclusiveWithMode(ctx, work.locator.DirectoryName, 0o700)
	if err != nil {
		return nil, stagingFailure(fmt.Errorf("create private publication staging: %w", err), deliverydiagnostic.ActionCreateStagingDirectory, deliverydiagnostic.RolePublicationStaging)
	}
	work.created = true
	if err := work.identifyDirectory(ctx); err != nil {
		return nil, err
	}
	lock, err := work.dir.CreateExclusive(ctx, publicationStagingWriterLock)
	if err != nil {
		return nil, stagingFailure(fmt.Errorf("create publication delivery lease: %w", err), deliverydiagnostic.ActionCreateWriterMarker, deliverydiagnostic.RoleWriterMarker)
	}
	err = lock.BorrowRead(ctx, func(file *os.File) error {
		var err error
		work.locator.LeaseWitness, err = sourcefs.ReadStagedFileWitness(file)
		return err
	})
	if err == nil {
		err = lock.Sync(ctx)
	}
	if err := deliverydiagnostic.WithCleanup(
		stagingFailure(err, deliverydiagnostic.ActionInitializeWriterMarker, deliverydiagnostic.RoleWriterMarker),
		stagingCleanupFailure(lock.Close(), deliverydiagnostic.ActionCloseWriterMarker),
	); err != nil {
		return nil, fmt.Errorf("initialize publication delivery lease: %w", err)
	}
	if err := work.acquireLease(ctx); err != nil {
		return nil, stagingFailure(err, deliverydiagnostic.ActionAcquireWriterMarker, deliverydiagnostic.RoleWriterMarker)
	}
	return work, nil
}

func stagingFailure(err error, action deliverydiagnostic.Action, role deliverydiagnostic.Role) error {
	facts := deliverydiagnostic.Facts{Stage: deliverydiagnostic.StagePreparingFile, Action: action, Role: role}
	switch {
	case errors.Is(err, sourcefs.ErrStagedWitnessUnavailable):
		facts.Reason = deliverydiagnostic.ReasonFileWitnessUnavailable
	case errors.Is(err, errSimplePublicationStagingBusy):
		facts.Reason = "resource_busy"
	case errors.Is(err, fs.ErrPermission):
		facts.Reason = deliverydiagnostic.ReasonPermissionDenied
		facts.NextStep = deliverydiagnostic.NextCheckPermissions
	}
	return deliverydiagnostic.WithFacts(err, facts)
}

func stagingCleanupFailure(err error, action deliverydiagnostic.Action) error {
	role := deliverydiagnostic.RolePublicationStaging
	if action == deliverydiagnostic.ActionCloseWriterMarker {
		role = deliverydiagnostic.RoleWriterMarker
	}
	return deliverydiagnostic.WithFacts(err, deliverydiagnostic.Facts{
		Stage: deliverydiagnostic.StageCleaningUp, Action: action, Role: role,
	})
}

func openSimplePublicationStaging(ctx context.Context, root sourcefs.OutputDirectory, outputRoot, targetRelative string, locator simplePublicationStagingLocator) (_ *simplePublicationStaging, resultErr error) {
	name, hasPrefix := strings.CutPrefix(locator.DirectoryName, simplePublicationStagingPrefix)
	if !hasPrefix || !validPublicationStagingName(name) || !locator.LeaseWitness.Valid() {
		return nil, errors.New("invalid publication delivery staging locator")
	}
	work, err := pinSimplePublicationStagingParent(ctx, root, outputRoot, targetRelative, locator)
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = deliverydiagnostic.WithCleanup(resultErr, stagingCleanupFailure(work.close(), deliverydiagnostic.ActionCloseStaging))
		}
	}()
	work.dir, err = openExistingPublicationStagingDir(ctx, work.parent, locator.DirectoryName)
	if err != nil {
		return nil, fmt.Errorf("open private publication staging: %w", err)
	}
	if err := work.identifyDirectory(ctx); err != nil {
		return nil, err
	}
	if err := work.acquireLease(ctx); err != nil {
		facts := deliverydiagnostic.Facts{Action: deliverydiagnostic.ActionAcquireWriterMarker, Role: deliverydiagnostic.RoleWriterMarker}
		if errors.Is(err, errSimplePublicationStagingBusy) {
			facts.Reason = "resource_busy"
		} else if errors.Is(err, sourcefs.ErrStagedWitnessUnavailable) {
			facts.Reason = deliverydiagnostic.ReasonFileWitnessUnavailable
		}
		return nil, deliverydiagnostic.WithFacts(err, facts)
	}
	return work, nil
}

func pinSimplePublicationStagingParent(ctx context.Context, root sourcefs.OutputDirectory, outputRoot, targetRelative string, locator simplePublicationStagingLocator) (_ *simplePublicationStaging, resultErr error) {
	if root == nil || !filepath.IsAbs(outputRoot) || filepath.Clean(outputRoot) != outputRoot ||
		!fs.ValidPath(targetRelative) || targetRelative == "." || strings.ContainsAny(targetRelative, "\\:\x00") {
		return nil, errors.New("invalid publication delivery target or output root")
	}
	rootID, err := root.Identity(ctx)
	if err != nil {
		return nil, err
	}
	named, err := sourcefs.NewOutputOpener().OpenRoot(ctx, outputRoot)
	if err != nil {
		return nil, err
	}
	namedID, err := named.Identity(ctx)
	if err := errors.Join(err, named.Close()); err != nil {
		return nil, err
	}
	if namedID != rootID {
		return nil, errors.New("publication delivery output root changed")
	}
	parent, chain, err := openExistingPublicationParent(ctx, root, targetRelative)
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			closeOutputChain(chain)
		}
	}()
	parentID, err := parent.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
		return nil, err
	}
	return &simplePublicationStaging{
		root: root, parent: parent, parentID: parentID, chain: chain,
		locator:  locator,
		absolute: filepath.Join(outputRoot, filepath.FromSlash(path.Dir(targetRelative)), locator.DirectoryName),
	}, nil
}

func (work *simplePublicationStaging) identifyDirectory(ctx context.Context) error {
	var err error
	work.dirID, err = work.dir.Identity(ctx)
	if err != nil {
		return err
	}
	if work.dirID.Platform != work.parentID.Platform || work.dirID.Volume != work.parentID.Volume {
		return errors.New("private publication staging is not on the destination filesystem")
	}
	return work.verifyDirectory(ctx)
}

func (work *simplePublicationStaging) verifyDirectory(ctx context.Context) error {
	if err := verifyPublicationParentChain(ctx, work.root, work.chain); err != nil {
		return err
	}
	return work.parent.VerifyChild(ctx, work.locator.DirectoryName, work.dirID)
}

func (work *simplePublicationStaging) acquireLease(ctx context.Context) error {
	mutation, ok := work.dir.(sourcefs.OutputMutation)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	native, lockOnOpen := work.dir.(sourcefs.OutputExistingLeaseOpener)
	var lease sourcefs.RegularFile
	var err error
	if lockOnOpen {
		lease, err = native.TryOpenExistingLease(ctx, publicationStagingWriterLock)
	} else {
		lease, err = mutation.OpenExistingRegular(ctx, publicationStagingWriterLock)
	}
	if err != nil {
		return fmt.Errorf("open original publication delivery lease: %w", err)
	}
	if lease == nil {
		return errSimplePublicationStagingBusy
	}
	work.lease = lease
	if err := lease.Borrow(ctx, func(file *os.File) error {
		witness, err := sourcefs.ReadStagedFileWitness(file)
		if err != nil {
			return err
		}
		if witness != work.locator.LeaseWitness {
			return errors.New("publication delivery lease was replaced")
		}
		if lockOnOpen {
			return nil
		}
		acquired, err := tools.TryPublicationStagingLease(file)
		if err == nil && !acquired {
			return errSimplePublicationStagingBusy
		}
		return err
	}); err != nil {
		return fmt.Errorf("acquire publication delivery lease: %w", err)
	}
	work.leaseInfo, err = lease.Stat(ctx)
	if err != nil {
		return err
	}
	return work.verify(ctx)
}

func (work *simplePublicationStaging) verify(ctx context.Context) error {
	if work.lease == nil {
		return errors.New("publication delivery staging is not leased")
	}
	if err := work.verifyDirectory(ctx); err != nil {
		return err
	}
	mutation := work.dir.(sourcefs.OutputMutation)
	named, err := mutation.OpenExistingRegular(ctx, publicationStagingWriterLock)
	if err != nil {
		return err
	}
	info, err := named.Stat(ctx)
	if err := errors.Join(err, named.Close()); err != nil {
		return err
	}
	if !samePublicationCandidateMeasurement(work.leaseInfo, info) || info.Size() != 0 {
		return errors.New("publication delivery lease entry changed")
	}
	return nil
}

// withLease lets the command runner transfer the native lease to its child
// processes. The callback must complete synchronously and cannot retain ctx.
func (work *simplePublicationStaging) withLease(ctx context.Context, run func(context.Context) error) error {
	if err := work.verify(ctx); err != nil {
		return err
	}
	return work.lease.Borrow(ctx, func(file *os.File) error {
		return run(tools.WithPublicationStagingLease(ctx, file))
	})
}

func (work *simplePublicationStaging) syncCandidate(ctx context.Context, name string, info fs.FileInfo) error {
	if !validSimpleStagingCandidateName(name) || info == nil || !info.Mode().IsRegular() {
		return errors.New("invalid publication delivery candidate for sync")
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	syncer, ok := work.dir.(sourcefs.OutputRegularFileSync)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	if err := syncer.SyncExistingRegular(ctx, name, info); err != nil {
		return fmt.Errorf("sync publication delivery candidate: %w", err)
	}
	if err := syncPublicationDirectories(ctx, work.dir, work.parent); err != nil {
		return err
	}
	if err := syncPublicationPinnedAncestors(ctx, work.chain); err != nil {
		return err
	}
	return work.verify(ctx)
}

// observeSimplePublicationCandidate measures the held object, not just its
// bytes. Ordinary publication intentionally has no prepared-staging size limit.
func observeSimplePublicationCandidate(ctx context.Context, dir sourcefs.OutputDirectory, name string) (
	_ fs.FileInfo, _ string, _ sourcefs.StagedFileWitness, resultErr error,
) {
	mutation, ok := dir.(sourcefs.OutputMutation)
	if !ok {
		return nil, "", sourcefs.StagedFileWitness{}, sourcefs.ErrUnsupported
	}
	file, err := mutation.OpenExistingRegular(ctx, name)
	if err != nil {
		return nil, "", sourcefs.StagedFileWitness{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	before, err := file.Stat(ctx)
	if err != nil {
		return nil, "", sourcefs.StagedFileWitness{}, err
	}
	var witness sourcefs.StagedFileWitness
	if err := file.Borrow(ctx, func(open *os.File) error {
		var err error
		witness, err = sourcefs.ReadStagedFileWitness(open)
		return err
	}); err != nil {
		return nil, "", sourcefs.StagedFileWitness{}, err
	}
	digest, err := digestRegular(ctx, file)
	if err != nil {
		return nil, "", sourcefs.StagedFileWitness{}, err
	}
	after, err := file.Stat(ctx)
	if err != nil || !samePublicationCandidateMeasurement(before, after) {
		return nil, "", sourcefs.StagedFileWitness{}, errors.Join(err, errors.New("publication candidate changed during checksum verification"))
	}
	if err := verifyPublicationCandidateMeasurement(ctx, dir, name, after); err != nil {
		return nil, "", sourcefs.StagedFileWitness{}, err
	}
	return after, digest, witness, nil
}

func validSimpleStagingCandidateName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.EqualFold(name, publicationStagingWriterLock) &&
		!strings.ContainsAny(name, "/\\:\x00")
}

// prunePreparation is only for the delivery that created this private
// directory, after all its writers have stopped and before issuing a permit.
// The stricter cleanup method is used for reopening persisted staging.
func (work *simplePublicationStaging) prunePreparation(ctx context.Context, keepCandidateName string) error {
	if !work.created || keepCandidateName != "" && !validSimpleStagingCandidateName(keepCandidateName) {
		return errors.New("publication preparation scratch is not owned by this delivery")
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	return pruneSimplePublicationDirectory(ctx, work.dir, work.dirID, work.verify, keepCandidateName, publicationStagingWriterLock)
}

func pruneSimplePublicationDirectory(ctx context.Context, dir sourcefs.OutputDirectory, id sourcefs.DirectoryIdentity, verify func(context.Context) error, keepCandidate, keepLease string) error {
	reader, readable := dir.(sourcefs.OutputDirectoryReader)
	cleanup, cleanable := dir.(sourcefs.OutputCleanup)
	mutation, openable := dir.(sourcefs.OutputMutation)
	if !readable || !cleanable || !openable {
		return sourcefs.ErrUnsupported
	}
	entries, err := reader.ReadDir(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name == keepCandidate || entry.Name == keepLease {
			continue
		}
		switch entry.Kind {
		case sourcefs.KindRegular:
			file, err := mutation.OpenExistingRegular(ctx, entry.Name)
			if err != nil {
				return err
			}
			info, err := file.Stat(ctx)
			if err := errors.Join(err, file.Close()); err != nil {
				return err
			}
			if err := verify(ctx); err != nil {
				return err
			}
			if err := cleanup.RemoveOwnedRegular(ctx, entry.Name, id, info); err != nil {
				return err
			}
		case sourcefs.KindDir:
			child, err := openExistingPublicationStagingDir(ctx, dir, entry.Name)
			if err != nil {
				return err
			}
			childID, err := child.Identity(ctx)
			if err == nil && (childID.Platform != id.Platform || childID.Volume != id.Volume) {
				err = errors.New("publication preparation scratch crosses filesystems")
			}
			verifyChild := func(ctx context.Context) error {
				if err := verify(ctx); err != nil {
					return err
				}
				return dir.VerifyChild(ctx, entry.Name, childID)
			}
			if err == nil {
				err = verifyChild(ctx)
			}
			if err == nil {
				err = pruneSimplePublicationDirectory(ctx, child, childID, verifyChild, "", "")
			}
			if err := errors.Join(err, child.Close()); err != nil {
				return err
			}
			if err := verifyChild(ctx); err != nil {
				return err
			}
			if err := cleanup.RemoveEmptyChildDir(ctx, entry.Name, id, childID); err != nil {
				return err
			}
		default:
			return errors.New("unexpected entry in publication preparation scratch")
		}
	}
	return nil
}

// cleanup is only for settled or definitively unstarted work. In recovery it
// cannot sweep any scratch, foreign regular file, link, or replacement entry.
// info is nil only when candidateName is known absent.
func (work *simplePublicationStaging) cleanup(ctx context.Context, candidateName string, info fs.FileInfo) error {
	if (candidateName != "" || info != nil) && !validSimpleStagingCandidateName(candidateName) {
		return errors.New("invalid publication delivery cleanup candidate")
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	reader, readable := work.dir.(sourcefs.OutputDirectoryReader)
	cleanup, cleanable := work.dir.(sourcefs.OutputCleanup)
	parentCleanup, parentCleanable := work.parent.(sourcefs.OutputCleanup)
	if !readable || !cleanable || !parentCleanable {
		return sourcefs.ErrUnsupported
	}
	entries, err := reader.ReadDir(ctx)
	if err != nil {
		return err
	}
	var candidateFound bool
	for _, entry := range entries {
		if entry.Kind != sourcefs.KindRegular {
			return errors.New("unexpected entry in private publication staging")
		}
		switch {
		case entry.Name == publicationStagingWriterLock:
		case entry.Name == candidateName && info != nil:
			candidateFound = true
		default:
			return errors.New("unexpected file in private publication staging")
		}
	}
	if info != nil {
		if !candidateFound {
			return errors.New("expected publication candidate is no longer staged")
		}
		if err := cleanup.RemoveOwnedRegular(ctx, candidateName, work.dirID, info); err != nil {
			return err
		}
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	if err := cleanup.RemoveOwnedRegular(ctx, publicationStagingWriterLock, work.dirID, work.leaseInfo); err != nil {
		return err
	}
	// Windows finalizes the deletion only once the remaining handle closes.
	// Mark the exact marker for deletion while leased, then close it before
	// removing the identity-matched empty directory.
	if err := work.lease.Close(); err != nil {
		return err
	}
	work.lease = nil
	if err := work.dir.Close(); err != nil {
		return err
	}
	work.dir = nil
	if err := parentCleanup.RemoveEmptyChildDir(ctx, work.locator.DirectoryName, work.parentID, work.dirID); err != nil {
		return err
	}
	return syncPublicationDirectories(ctx, work.parent)
}

// Closing is deliberately non-destructive; use it for an ambiguous install.
func (work *simplePublicationStaging) close() error {
	var err error
	if work.lease != nil {
		err = work.lease.Close()
		work.lease = nil
	}
	if work.dir != nil {
		err = errors.Join(err, work.dir.Close())
		work.dir = nil
	}
	closeOutputChain(work.chain)
	work.chain = nil
	return err
}
