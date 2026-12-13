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
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const simplePublicationStagingPrefix = ".publication-delivery-"

var errSimplePublicationStagingBusy = errors.New("publication delivery staging lease is held")
var errSimplePublicationVersionUnavailable = errors.New("publication file has no observed version")
var errSimplePublicationCandidateAbsent = errors.New("publication candidate was absent at open")

// The directory is relative to the reserved target's parent, never an
// independently resolved path. Reopening requires the existing marker with
// the registered token and version, under an exclusive writer lock.
type simplePublicationStagingLocator struct {
	DirectoryName string
	LeaseToken    uuid.UUID
	LeaseVersion  fileversion.Stamp
}

type simplePublicationStaging struct {
	root, parent, dir sourcefs.OutputDirectory
	chain             []recoveryDirectory
	outputRoot        string
	absolute          string
	locator           simplePublicationStagingLocator
	lease             sourcefs.RegularFile
	leaseInfo         fs.FileInfo
	created           bool
	files             map[string]fs.FileInfo
	inspection        *simplePublicationInspection
}

type simplePublicationInspection struct {
	name  string
	dir   sourcefs.OutputDirectory
	files map[string]fs.FileInfo
}

func (executor *PublicationExecutor) allocateSimplePublicationStaging(
	ctx context.Context,
	guard persistence.PublicationDeliveryGuard,
	root sourcefs.OutputDirectory,
	outputRoot, targetRelative string,
	nodes []persistence.PublicationNamespaceNode,
) (*simplePublicationStaging, error) {
	registration, err := executor.registerPublicationWorkspace(ctx, guard, persistence.PublicationWorkspaceOrdinary, outputRoot, targetRelative)
	if err != nil {
		return nil, err
	}
	if err := executor.ensureSimplePublicationParent(ctx, guard, root, targetRelative, nodes); err != nil {
		return nil, err
	}
	return createRegisteredSimplePublicationStaging(ctx, root, outputRoot, targetRelative, registration)
}

func (executor *PublicationExecutor) ensureSimplePublicationParent(ctx context.Context, guard persistence.PublicationDeliveryGuard,
	root sourcefs.OutputDirectory, targetRelative string, nodes []persistence.PublicationNamespaceNode,
) error {
	if executor.coordinator != nil {
		for _, node := range nodes {
			if node.NodeKind == "file" && node.RelativePath == targetRelative {
				// Exclude writers which would use an ancestor as a file, but
				// allow siblings to reopen a directory created concurrently.
				if keys := publicationAncestorResources(guard.Epoch, node.CanonicalKey); len(keys) != 0 {
					release, err := executor.coordinator.Acquire(ctx, keys)
					if err != nil {
						return err
					}
					defer release()
				}
				break
			}
		}
	}
	parent, err := openPublicationTargetParent(ctx, root, targetRelative, nodes)
	if err != nil {
		return fmt.Errorf("open publication destination parent: %w", err)
	}
	if parent != root {
		return parent.Close()
	}
	return nil
}

func createRegisteredSimplePublicationStaging(ctx context.Context, root sourcefs.OutputDirectory, outputRoot, targetRelative string, registration publicationWorkspaceRegistration) (_ *simplePublicationStaging, resultErr error) {
	workspaceName := registration.name()
	workspaceID := registration.workspace.ID
	if workspaceID == uuid.Nil || workspaceName != simplePublicationStagingPrefix+workspaceID.String() {
		return nil, errors.New("invalid publication delivery staging directory name")
	}
	work, err := pinSimplePublicationStagingParent(ctx, root, outputRoot, targetRelative, simplePublicationStagingLocator{
		DirectoryName: workspaceName,
		LeaseToken:    workspaceID,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = withPublicationBootstrapCleanup(resultErr, stagingCleanupFailure(work.close(), deliverydiagnostic.ActionCloseStaging))
		}
	}()
	boot := publicationWorkspaceBootstrap{
		parent:       work.parent,
		name:         workspaceName,
		registration: registration,
		verifyParent: func(ctx context.Context) error { return verifyPublicationParentChain(ctx, work.root, work.chain) },
	}
	defer boot.rollbackOnError(ctx, &resultErr)
	if err := boot.create(ctx, work.locator.LeaseToken.String(), publicationWorkspaceCreator{sourcefs.CreateOwnedDirectory, sourcefs.CreateOwnedRegular}); err != nil {
		return nil, err
	}
	work.locator.LeaseVersion = boot.markerVersion
	work.leaseInfo, err = work.verifyLeaseMarker(ctx, boot.lease)
	if err != nil {
		return nil, stagingFailure(err, deliverydiagnostic.ActionAcquireWriterMarker, deliverydiagnostic.RoleWriterMarker)
	}
	work.dir, work.lease = boot.dir, boot.lease
	work.created = true
	work.files = make(map[string]fs.FileInfo)
	return work, nil
}

func stagingFailure(err error, action deliverydiagnostic.Action, role deliverydiagnostic.Role) error {
	facts := deliverydiagnostic.Facts{Stage: deliverydiagnostic.StagePreparingFile, Action: action, Role: role}
	switch {
	case errors.Is(err, errSimplePublicationVersionUnavailable):
		facts.Reason = deliverydiagnostic.ReasonFileVersionUnavailable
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

func validSimplePublicationStagingName(name string) bool {
	id, hasPrefix := strings.CutPrefix(name, simplePublicationStagingPrefix)
	return hasPrefix && validPublicationStagingName(id)
}

func openSimplePublicationStaging(ctx context.Context, root sourcefs.OutputDirectory, outputRoot, targetRelative string, locator simplePublicationStagingLocator) (_ *simplePublicationStaging, resultErr error) {
	if !validSimplePublicationStagingName(locator.DirectoryName) || locator.LeaseToken == uuid.Nil || !locator.LeaseVersion.Valid() {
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
	if err := work.verifyDirectory(ctx); err != nil {
		return nil, err
	}
	if err := work.acquireLease(ctx); err != nil {
		facts := deliverydiagnostic.Facts{Action: deliverydiagnostic.ActionAcquireWriterMarker, Role: deliverydiagnostic.RoleWriterMarker}
		if errors.Is(err, errSimplePublicationStagingBusy) {
			facts.Reason = "resource_busy"
		}
		return nil, deliverydiagnostic.WithFacts(err, facts)
	}
	return work, nil
}

func pinSimplePublicationStagingParent(ctx context.Context, root sourcefs.OutputDirectory, outputRoot, targetRelative string, locator simplePublicationStagingLocator) (_ *simplePublicationStaging, resultErr error) {
	if root == nil || !filepath.IsAbs(outputRoot) || filepath.Clean(outputRoot) != outputRoot ||
		!fs.ValidPath(targetRelative) || strings.ContainsAny(targetRelative, "\\:\x00") ||
		!validSimpleStagingCandidateName(path.Base(targetRelative)) {
		return nil, errors.New("invalid publication delivery target or output root")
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
	if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
		return nil, err
	}
	return &simplePublicationStaging{
		root: root, parent: parent, chain: chain, outputRoot: outputRoot,
		locator: locator, absolute: filepath.Join(outputRoot, filepath.FromSlash(path.Dir(targetRelative)), locator.DirectoryName),
	}, nil
}

func (work *simplePublicationStaging) verifyDirectory(ctx context.Context) error {
	if err := verifyPublicationParentChain(ctx, work.root, work.chain); err != nil {
		return err
	}
	return work.parent.VerifyChild(ctx, work.locator.DirectoryName)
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
	work.leaseInfo, err = work.verifyLeaseMarker(ctx, lease)
	if err != nil {
		return err
	}
	return work.verify(ctx)
}

func (work *simplePublicationStaging) verifyLeaseMarker(ctx context.Context, marker sourcefs.RegularFile) (fs.FileInfo, error) {
	token := work.locator.LeaseToken.String()
	info, err := marker.Stat(ctx)
	if err != nil {
		return nil, err
	}
	changed := errors.New("publication delivery lease entry changed")
	if !work.locator.LeaseVersion.Matches(info) || info.Size() != int64(len(token)) {
		return nil, changed
	}
	if err := marker.Borrow(ctx, func(file *os.File) error {
		var actual [36]byte // canonical UUID string
		if _, err := file.ReadAt(actual[:], 0); err != nil {
			return err
		}
		if string(actual[:]) != token {
			return changed
		}
		return nil
	}); err != nil {
		return nil, err
	}
	after, err := marker.Stat(ctx)
	if err != nil || !work.locator.LeaseVersion.Matches(after) {
		return nil, errors.Join(err, changed)
	}
	return after, nil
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
	_, err = work.verifyLeaseMarker(ctx, named)
	return errors.Join(err, named.Close())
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

// Ordinary publication intentionally has no prepared-staging size limit.
func observeSimplePublicationCandidate(ctx context.Context, dir sourcefs.OutputDirectory, name string) (
	_ fs.FileInfo, _ string, resultErr error,
) {
	mutation, ok := dir.(sourcefs.OutputMutation)
	if !ok {
		return nil, "", sourcefs.ErrUnsupported
	}
	file, err := mutation.OpenExistingRegular(ctx, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = errors.Join(errSimplePublicationCandidateAbsent, err)
		}
		return nil, "", err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	before, err := file.Stat(ctx)
	if err != nil {
		return nil, "", err
	}
	if _, ok := fileversion.Observe(before); !ok {
		return nil, "", errSimplePublicationVersionUnavailable
	}
	digest, err := digestObservedPublicationFile(ctx, file)
	if err != nil {
		return nil, "", err
	}
	after, err := file.Stat(ctx)
	if err != nil || !samePublicationCandidateMeasurement(before, after) {
		return nil, "", errors.Join(err, errors.New("publication candidate changed during checksum verification"))
	}
	if err := verifyPublicationCandidateMeasurement(ctx, dir, name, after); err != nil {
		return nil, "", err
	}
	return after, digest, nil
}

func validSimpleStagingCandidateName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.EqualFold(name, publicationStagingWriterLock) &&
		!strings.ContainsAny(name, "/\\:\x00")
}

func (work *simplePublicationStaging) createInspection(ctx context.Context) (string, error) {
	if !work.created || work.inspection != nil {
		return "", errors.New("publication inspection directory is unavailable")
	}
	if err := work.verify(ctx); err != nil {
		return "", err
	}
	creator, ok := work.dir.(sourcefs.OutputDirectoryModeCreator)
	if !ok {
		return "", sourcefs.ErrUnsupported
	}
	name := ".current-inspection-" + uuid.NewString()
	dir, err := creator.CreateDirExclusiveWithMode(ctx, name, 0o700)
	if err != nil {
		return "", err
	}
	work.inspection = &simplePublicationInspection{name: name, dir: dir, files: make(map[string]fs.FileInfo)}
	return filepath.Join(work.absolute, name), nil
}

// rememberScratch is called immediately after preparation creates a known
// file. Cleanup never registers files or opens newly discovered directories.
func (work *simplePublicationStaging) rememberScratch(ctx context.Context, filename string) error {
	if !work.created {
		return errors.New("publication preparation scratch is not owned by this delivery")
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	dir, files := work.dir, work.files
	name := filepath.Base(filename)
	if inspection := work.inspection; inspection != nil && inspection.dir != nil &&
		filepath.Dir(filename) == filepath.Join(work.absolute, inspection.name) {
		dir, files = inspection.dir, inspection.files
	} else if filepath.Dir(filename) != work.absolute {
		return errors.New("publication preparation scratch is outside its registered directory")
	}
	if !validSimpleStagingCandidateName(name) {
		return errors.New("invalid publication preparation scratch filename")
	}
	mutation, ok := dir.(sourcefs.OutputMutation)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	file, err := mutation.OpenExistingRegular(ctx, name)
	if err != nil {
		return err
	}
	info, err := file.Stat(ctx)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if _, ok := fileversion.Observe(info); !ok {
		return errSimplePublicationVersionUnavailable
	}
	files[name] = info
	return nil
}

// prunePreparation removes only scratch registered by this live delivery,
// after its writers have stopped and before issuing a permit.
func (work *simplePublicationStaging) prunePreparation(ctx context.Context, keepCandidateName string) error {
	if !work.created || keepCandidateName != "" && work.files[keepCandidateName] == nil {
		return errors.New("publication preparation scratch is not owned by this delivery")
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	cleanup, ok := work.dir.(sourcefs.OutputCleanup)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	if err := work.removePreparationFiles(ctx, work.dir, work.files, keepCandidateName); err != nil {
		return err
	}
	if inspection := work.inspection; inspection != nil {
		if inspection.dir != nil {
			// Use the original handle, never open a directory found at the name.
			if err := work.removePreparationFiles(ctx, inspection.dir, inspection.files, ""); err != nil {
				return err
			}
			err := inspection.dir.Close()
			inspection.dir = nil
			if err != nil {
				return err
			}
		}
		if err := work.verify(ctx); err != nil {
			return err
		}
		if err := cleanup.RemoveEmptyChildDir(ctx, inspection.name); err != nil {
			return err
		}
		work.inspection = nil
	}
	reader, ok := work.dir.(sourcefs.OutputDirectoryReader)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	entries, err := reader.ReadDir(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Kind != sourcefs.KindRegular || entry.Name != publicationStagingWriterLock && entry.Name != keepCandidateName {
			return errors.New("unexpected entry in publication preparation scratch")
		}
	}
	return nil
}

func (work *simplePublicationStaging) removePreparationFiles(ctx context.Context, dir sourcefs.OutputDirectory, files map[string]fs.FileInfo, keep string) error {
	cleanup, ok := dir.(sourcefs.OutputCleanup)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	for name, info := range files {
		if name == keep {
			continue
		}
		if err := work.verify(ctx); err != nil {
			return err
		}
		if err := cleanup.RemoveOwnedRegular(ctx, name, info); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		delete(files, name)
	}
	return nil
}

func (work *simplePublicationStaging) cleanupAfterDelivery(ctx context.Context, commands *simplePublicationTrackingRunner,
	issuedPermit bool, candidateName string, expected *persistence.PublicationFileIdentity,
) error {
	if commands.QuiescenceUnknown() {
		return nil
	}
	if !issuedPermit {
		if err := work.prunePreparation(ctx, ""); err != nil {
			return err
		}
	}
	return work.cleanup(ctx, candidateName, expected)
}

// cleanup is only for settled or definitively unstarted work. In recovery it
// cannot sweep any scratch, foreign regular file, link, or replacement entry.
// expected is nil only when candidateName is known absent.
func (work *simplePublicationStaging) cleanup(ctx context.Context, candidateName string, expected *persistence.PublicationFileIdentity) error {
	if (candidateName != "" || expected != nil) && !validSimpleStagingCandidateName(candidateName) {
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
		case entry.Name == candidateName && expected != nil:
			candidateFound = true
		default:
			return errors.New("unexpected file in private publication staging")
		}
	}
	if expected != nil {
		if !candidateFound {
			return errors.New("expected publication candidate is no longer staged")
		}
		info, digest, err := observeSimplePublicationCandidate(ctx, work.dir, candidateName)
		if err != nil || !ordinaryFileMatches(info, digest, *expected) {
			return errors.Join(err, errors.New("publication cleanup candidate version changed"))
		}
		if err := work.verify(ctx); err != nil {
			return err
		}
		if err := cleanup.RemoveOwnedRegular(ctx, candidateName, info); err != nil {
			return err
		}
	}
	if err := work.verify(ctx); err != nil {
		return err
	}
	if err := cleanup.RemoveOwnedRegular(ctx, publicationStagingWriterLock, work.leaseInfo); err != nil {
		return err
	}
	// Windows finalizes the deletion only once the remaining handle closes.
	// Mark the exact marker for deletion while leased, then close it before
	// removing the registered empty directory.
	if err := work.lease.Close(); err != nil {
		return err
	}
	work.lease = nil
	if err := work.dir.Close(); err != nil {
		return err
	}
	work.dir = nil
	if err := verifyPublicationParentChain(ctx, work.root, work.chain); err != nil {
		return err
	}
	if err := parentCleanup.RemoveEmptyChildDir(ctx, work.locator.DirectoryName); err != nil {
		return err
	}
	return syncPublicationDirectories(ctx, work.parent)
}

// Closing is deliberately non-destructive; use it for an ambiguous install.
func (work *simplePublicationStaging) close() error {
	var err error
	if work.inspection != nil && work.inspection.dir != nil {
		err = work.inspection.dir.Close()
		work.inspection.dir = nil
	}
	if work.lease != nil {
		err = errors.Join(err, work.lease.Close())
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
