package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const sourceAnalysisCopyBufferSize = 128 * 1024

// ErrSourceAnalysisInputChanged identifies a confirmed source size or
// microsecond-precision mtime mismatch. Other source access failures remain
// ordinary errors so that they can be retried or diagnosed.
var ErrSourceAnalysisInputChanged = errors.New("source analysis input changed")

// ErrSourceAnalysisInputMissing distinguishes a missing source path from
// failures opening the staging area or managed tools.
var ErrSourceAnalysisInputMissing = errors.New("source analysis input missing")

type sourceAnalysisInputRepository interface {
	GetSourceAnalysisInputSnapshot(context.Context, uuid.UUID) (*persistence.SourceAnalysisWork, *persistence.SourceLocation, *persistence.SourceRoot, error)
}

type sourceAnalysisArtifactRepository interface {
	Acquire(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence, string) (*persistence.SourceAnalysisArtifact, error)
	MarkReady(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence, fileversion.Stamp) (*persistence.SourceAnalysisArtifact, error)
	ForgetUncreated(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence) error
}

type retainedSourceAnalysisArtifactRepository interface {
	GetBinding(context.Context, uuid.UUID) (*persistence.SourceAnalysisArtifact, error)
	ListRetained(context.Context, uuid.UUID) ([]*persistence.SourceAnalysisArtifact, error)
	BindRetained(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence, string) (*persistence.SourceAnalysisArtifact, error)
	InvalidateBinding(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence) error
}

type sourceAnalysisOutputDirectoryReader interface {
	GetWorkDirectory(context.Context) (string, bool, error)
}

// SourceAnalysisPreparedInput pins one source file and, in staged mode, its
// completed owned copy. Close releases handles; artifact cleanup is separate.
type SourceAnalysisPreparedInput struct {
	File            sourcefs.RegularFile
	ServerPath      string
	ArtifactID      *uuid.UUID
	ArtifactVersion fileversion.Stamp
	validate        func(context.Context) error
	close           func() error
}

type SourceAnalysisInputPreparing interface {
	PrepareMode(context.Context, persistence.SourceAnalysisArtifactFence, string) (*SourceAnalysisPreparedInput, error)
}

func (input *SourceAnalysisPreparedInput) Validate(ctx context.Context) error {
	if input == nil || input.validate == nil {
		return fmt.Errorf("prepared source analysis input is unavailable")
	}
	return input.validate(ctx)
}

func (input *SourceAnalysisPreparedInput) Close() error {
	if input == nil || input.close == nil {
		return nil
	}
	close := input.close
	input.close = nil
	return close()
}

// SourceAnalysisInputPreparer makes a single sequential, fenced copy of the
// authoritative inventory input into the configured work directory.
type SourceAnalysisInputPreparer struct {
	repository   sourceAnalysisInputRepository
	artifacts    sourceAnalysisArtifactRepository
	settings     sourceAnalysisOutputDirectoryReader
	sourceOpen   sourcefs.Opener
	outputOpen   sourcefs.OutputOpener
	newID        func() uuid.UUID
	createOutput func(context.Context, sourcefs.OutputDirectory, string) (sourcefs.OutputFile, sourcefs.CreationOutcome, error)
}

func NewSourceAnalysisInputPreparer(repository sourceAnalysisInputRepository, artifacts sourceAnalysisArtifactRepository, settings sourceAnalysisOutputDirectoryReader, sourceOpen sourcefs.Opener, outputOpen sourcefs.OutputOpener) *SourceAnalysisInputPreparer {
	if sourceOpen == nil {
		sourceOpen = sourcefs.NewOpener()
	}
	if outputOpen == nil {
		outputOpen = sourcefs.NewOutputOpener()
	}
	return &SourceAnalysisInputPreparer{repository: repository, artifacts: artifacts, settings: settings,
		sourceOpen: sourceOpen, outputOpen: outputOpen, newID: uuid.New, createOutput: sourcefs.CreateOwnedRegular}
}

// Prepare resolves all input paths from current persistence/settings state. The
// fence must identify the currently running delivery; the repository validates
// it again atomically at acquire and ready transitions.
func (preparer *SourceAnalysisInputPreparer) Prepare(ctx context.Context, fence persistence.SourceAnalysisArtifactFence) (*SourceAnalysisPreparedInput, error) {
	return preparer.PrepareMode(ctx, fence, "staged")
}

// PrepareMode uses the mode captured by the running work execution.
func (preparer *SourceAnalysisInputPreparer) PrepareMode(ctx context.Context, fence persistence.SourceAnalysisArtifactFence, mode string) (*SourceAnalysisPreparedInput, error) {
	if fence.WorkID == uuid.Nil || fence.OperationID == uuid.Nil || fence.OperationAttempt <= 0 || fence.JobID <= 0 {
		return nil, fmt.Errorf("prepare source analysis input: valid delivery fence is required")
	}
	work, location, root, err := preparer.readInputSnapshot(ctx, fence.WorkID)
	if err != nil {
		return nil, fmt.Errorf("prepare source analysis input: %w", err)
	}
	if work == nil || location == nil || root == nil || work.ID != fence.WorkID ||
		work.InvalidatedAt != nil || work.CurrentLocationID == nil ||
		*work.CurrentLocationID != work.LocationID || *work.CurrentLocationID != location.ID {
		return nil, fmt.Errorf("prepare source analysis input: source work is not current: %w", persistence.ErrSourceAnalysisStale)
	}
	if root.Stale() || root.InventoryPath == nil ||
		*root.InventoryPath != root.ConfiguredPath || work.ConfiguredPath != root.ConfiguredPath || work.InventoryPath != *root.InventoryPath ||
		work.SourceRootID != root.ID || location.SourceRootID != root.ID ||
		location.RelativePath != work.RelativePath ||
		!fileversion.Same(location.SizeBytes, location.Mtime, work.SizeBytes, work.Mtime) {
		cause := persistence.ErrSourceAnalysisStale
		if work.SourceRootID == root.ID && location.SourceRootID == root.ID {
			cause = deliverydiagnostic.InputChange(ctx, cause, "configured_path", work.ConfiguredPath != "", root.ConfiguredPath != "", work.ConfiguredPath != root.ConfiguredPath)
			cause = deliverydiagnostic.InputChange(ctx, cause, "relative_path", work.RelativePath != "", location.RelativePath != "", work.RelativePath != location.RelativePath)
		}
		return nil, fmt.Errorf("prepare source analysis input: source work identity is stale: %w", cause)
	}
	if mode == "in_place" {
		pinnedRoot, openErr := preparer.sourceOpen.OpenRoot(ctx, work.InventoryPath)
		if openErr != nil {
			return nil, sourceInputOpenError("open pinned inventory root", openErr)
		}
		file, openErr := sourcefs.OpenRegularAt(ctx, pinnedRoot, work.RelativePath)
		if openErr != nil {
			_ = pinnedRoot.Close()
			return nil, sourceInputOpenError("open pinned inventory file", openErr)
		}
		input := &SourceAnalysisPreparedInput{File: file, ServerPath: filepath.Join(work.InventoryPath, filepath.FromSlash(work.RelativePath))}
		input.validate = func(ctx context.Context) error {
			return preparer.verifySourceFileVersion(ctx, work, file)
		}
		input.close = func() error { return errors.Join(file.Close(), pinnedRoot.Close()) }
		if err := input.Validate(ctx); err != nil {
			_ = input.Close()
			return nil, err
		}
		return input, nil
	}
	if mode != "staged" {
		return nil, fmt.Errorf("prepare source analysis input: unsupported processing mode")
	}
	outputPath, configured, err := preparer.settings.GetWorkDirectory(ctx)
	if err != nil {
		return nil, fmt.Errorf("prepare source analysis input: read output directory: %w", err)
	}
	if !configured || outputPath == "" || !filepath.IsAbs(outputPath) {
		return nil, fmt.Errorf("prepare source analysis input: managed output directory is not configured")
	}
	if retained, ok := preparer.artifacts.(retainedSourceAnalysisArtifactRepository); ok {
		input, reusable, retainErr := preparer.prepareRetained(ctx, retained, fence, work, root, outputPath)
		if retainErr != nil {
			return nil, retainErr
		}
		if reusable {
			return input, nil
		}
	}
	artifactID := preparer.newID()
	artifact, err := preparer.artifacts.Acquire(ctx, artifactID, fence, outputPath)
	if err != nil {
		return nil, fmt.Errorf("prepare source analysis input: acquire staged artifact: %w", err)
	}
	if artifact == nil || artifact.ID != artifactID || artifact.WorkID != work.ID ||
		artifact.RelativeOutputPath != sourcefs.StagedArtifactPath(root.ID, work.ID, artifactID, work.RelativePath) ||
		!fileversion.Same(artifact.SourceSizeBytes, artifact.SourceMtime, work.SizeBytes, work.Mtime) ||
		artifact.OwnerOperationID != fence.OperationID || artifact.OwnerOperationAttempt != fence.OperationAttempt || artifact.OwnerJobID != fence.JobID ||
		artifact.State != persistence.SourceAnalysisArtifactAcquiring {
		return nil, fmt.Errorf("prepare source analysis input: artifact acquisition returned an invalid owner")
	}

	forgetUncreated := func(primary error) error {
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return sourceAnalysisAcquisitionError(primary, "forget uncreated source analysis artifact", preparer.artifacts.ForgetUncreated(settleCtx, artifactID, fence))
	}
	outputRoot, err := preparer.outputOpen.OpenRoot(ctx, outputPath)
	if err != nil {
		primary := fmt.Errorf("open managed output directory: %w", err)
		if outputRoot != nil {
			primary = sourceAnalysisAcquisitionError(primary, "close managed output directory", outputRoot.Close())
		}
		return nil, forgetUncreated(primary)
	}
	ownedDirs := []sourcefs.OutputDirectory{outputRoot}
	closeDirs := func() error {
		var closeErr error
		for i := len(ownedDirs) - 1; i >= 0; i-- {
			closeErr = errors.Join(closeErr, ownedDirs[i].Close())
		}
		return closeErr
	}
	currentDir := outputRoot
	outputComponents := []string{"analysis", "staging", root.ID.String(), work.ID.String()}
	for _, part := range outputComponents {
		next, openErr := currentDir.OpenOrCreateDir(ctx, part)
		if next != nil {
			ownedDirs = append(ownedDirs, next)
		}
		if openErr != nil {
			primary := fmt.Errorf("create staged output directory: %w", openErr)
			return nil, forgetUncreated(sourceAnalysisAcquisitionError(primary, "close staged output directories", closeDirs()))
		}
		currentDir = next
	}
	leaf := filepath.Base(filepath.FromSlash(artifact.RelativeOutputPath))
	outputFile, creation, err := preparer.createOutput(ctx, currentDir, leaf)
	var sourceRoot sourcefs.Directory
	var sourceFile sourcefs.RegularFile
	closeEverything := func() error {
		var closeErr error
		if outputFile != nil {
			closeErr = errors.Join(closeErr, outputFile.Close())
		}
		closeErr = errors.Join(closeErr, closeDirs())
		if sourceFile != nil {
			closeErr = errors.Join(closeErr, sourceFile.Close())
			sourceFile = nil
		}
		if sourceRoot != nil {
			closeErr = errors.Join(closeErr, sourceRoot.Close())
			sourceRoot = nil
		}
		return closeErr
	}
	verifyOutputDirectories := func(ctx context.Context) error {
		if err := outputRoot.Verify(ctx); err != nil {
			return err
		}
		for i, part := range outputComponents {
			if err := ownedDirs[i].VerifyChild(ctx, part); err != nil {
				return err
			}
		}
		return nil
	}
	readyAttempted := false
	failAcquisition := func(primary error) (*SourceAnalysisPreparedInput, error) {
		// Only the live exclusive creator can clean up before a staged version
		// is committed. A failed ready transaction may have committed; let the
		// registry reconcile it instead of removing a potentially ready copy.
		if !readyAttempted && creation == sourcefs.CreationCreated && outputFile != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			cleanupErr := preparer.removeFailedStagedCopy(cleanCtx, outputPath, artifact.RelativeOutputPath, outputFile)
			primary = sourceAnalysisAcquisitionError(primary, "remove exclusively created staged file", cleanupErr)
		}
		primary = sourceAnalysisAcquisitionError(primary, "close staged acquisition", closeEverything())
		if creation == sourcefs.CreationNotCreated && outputFile == nil {
			primary = forgetUncreated(primary)
		}
		return nil, primary
	}
	if err != nil {
		return failAcquisition(fmt.Errorf("create staged output file exclusively: %w", err))
	}
	if creation != sourcefs.CreationCreated || outputFile == nil {
		return failAcquisition(fmt.Errorf("create staged output file exclusively: no proven created handle"))
	}

	sourceRoot, err = preparer.sourceOpen.OpenRoot(ctx, work.InventoryPath)
	if err != nil {
		return failAcquisition(sourceInputOpenError("open pinned inventory root", err))
	}
	sourceFile, err = sourcefs.OpenRegularAt(ctx, sourceRoot, work.RelativePath)
	if err != nil {
		return failAcquisition(sourceInputOpenError("open pinned inventory file", err))
	}
	if err := preparer.verifySourceFileVersion(ctx, work, sourceFile); err != nil {
		return failAcquisition(fmt.Errorf("verify inventory namespace before copy: %w", err))
	}
	copied, err := copySourceOnce(ctx, sourceFile, outputFile, work.SizeBytes)
	if err != nil {
		if ctx.Err() == nil {
			if versionErr := preparer.verifySourceFileVersion(ctx, work, sourceFile); errors.Is(versionErr, ErrSourceAnalysisInputChanged) {
				err = errors.Join(err, versionErr)
			}
		}
		return failAcquisition(fmt.Errorf("copy source into staged artifact: %w", err))
	}
	if err := outputFile.Sync(ctx); err != nil {
		return failAcquisition(fmt.Errorf("sync staged source artifact: %w", err))
	}
	if copied != work.SizeBytes {
		return failAcquisition(fmt.Errorf("staged source copy has an unexpected size"))
	}
	destinationInfo, err := outputFile.Stat(ctx)
	if err != nil {
		return failAcquisition(fmt.Errorf("stat staged source artifact: %w", err))
	}
	staged, observed := fileversion.Observe(destinationInfo)
	if !observed || staged.SizeBytes != copied {
		return failAcquisition(fmt.Errorf("staged source artifact has an unexpected size or type"))
	}
	if err := preparer.verifySourceFileVersion(ctx, work, sourceFile); err != nil {
		return failAcquisition(fmt.Errorf("verify inventory namespace after copy: %w", err))
	}
	currentOutput, hasOutput, err := preparer.settings.GetWorkDirectory(ctx)
	if err != nil {
		return failAcquisition(fmt.Errorf("re-read managed output directory: %w", err))
	}
	if !hasOutput || currentOutput != outputPath {
		return failAcquisition(fmt.Errorf("managed output directory changed during staged copy"))
	}
	if err := verifyOutputDirectories(ctx); err != nil {
		return failAcquisition(fmt.Errorf("verify managed output path after copy: %w", err))
	}
	if err := verifyOutputFileNamespace(ctx, preparer.sourceOpen, outputPath, artifact.RelativeOutputPath, staged); err != nil {
		return failAcquisition(fmt.Errorf("verify staged artifact namespace after copy: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return failAcquisition(fmt.Errorf("publish staged source artifact: %w", err))
	}
	readyAttempted = true
	readyArtifact, err := preparer.artifacts.MarkReady(ctx, artifactID, fence, staged)
	if err != nil {
		return failAcquisition(fmt.Errorf("mark staged source artifact ready: %w", err))
	}
	if readyArtifact == nil || readyArtifact.ID != artifactID || readyArtifact.WorkID != work.ID || readyArtifact.State != persistence.SourceAnalysisArtifactReady ||
		readyArtifact.RelativeOutputPath != artifact.RelativeOutputPath ||
		!readyArtifact.StagedVersion().Matches(destinationInfo) ||
		!fileversion.Same(readyArtifact.SourceSizeBytes, readyArtifact.SourceMtime, work.SizeBytes, work.Mtime) ||
		readyArtifact.OwnerOperationID != fence.OperationID || readyArtifact.OwnerOperationAttempt != fence.OperationAttempt || readyArtifact.OwnerJobID != fence.JobID {
		return failAcquisition(fmt.Errorf("mark staged source artifact ready returned an invalid owner"))
	}
	input := &SourceAnalysisPreparedInput{File: outputReadAdapter{OutputFile: outputFile}, ServerPath: filepath.Join(outputPath, filepath.FromSlash(artifact.RelativeOutputPath)), ArtifactID: &artifactID, ArtifactVersion: staged, close: closeEverything}
	input.validate = func(ctx context.Context) error {
		if err := preparer.verifySourceFileVersion(ctx, work, sourceFile); err != nil {
			return err
		}
		outputInfo, err := outputFile.Stat(ctx)
		if err != nil {
			return err
		}
		if !staged.Matches(outputInfo) {
			return fmt.Errorf("staged source artifact changed")
		}
		if err := verifyOutputDirectories(ctx); err != nil {
			return err
		}
		return verifyOutputFileNamespace(ctx, preparer.sourceOpen, outputPath, artifact.RelativeOutputPath, staged)
	}
	return input, nil
}

func sourceAnalysisAcquisitionError(primary error, action string, secondary error) error {
	if secondary == nil {
		return primary
	}
	// Report cleanup/settlement diagnostics without making them the typed reason
	// for the original acquisition failure (for example, cleanup timing out).
	return fmt.Errorf("%w; %s: %v", primary, action, secondary)
}

func (preparer *SourceAnalysisInputPreparer) removeFailedStagedCopy(ctx context.Context, outputPath, relativePath string, file sourcefs.OutputFile) error {
	currentOutput, configured, err := preparer.settings.GetWorkDirectory(ctx)
	if err != nil {
		return fmt.Errorf("read managed output directory: %w", err)
	}
	if !configured || currentOutput != outputPath {
		return fmt.Errorf("managed output directory changed")
	}
	info, err := file.Stat(ctx)
	if err != nil {
		return fmt.Errorf("stat created staged file: %w", err)
	}
	version, observed := fileversion.Observe(info)
	if !observed {
		return fmt.Errorf("created staged file has no regular-file version")
	}
	// Resolve the registered path anew so an old pinned parent cannot redirect
	// removal into a renamed directory. Keep the acquiring row: after restart
	// it can settle absence, but cannot remove any present unversioned file.
	_, err = sourcefs.NewCleaner().RemoveRegisteredVersion(ctx, outputPath, relativePath, version)
	return err
}

// readInputSnapshot must perform no file IO and take no write lock. The source
// file is opened and validated only after all identities were captured together.
func (preparer *SourceAnalysisInputPreparer) readInputSnapshot(ctx context.Context, workID uuid.UUID) (*persistence.SourceAnalysisWork, *persistence.SourceLocation, *persistence.SourceRoot, error) {
	work, location, root, err := preparer.repository.GetSourceAnalysisInputSnapshot(ctx, workID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read work, location, and source root: %w", err)
	}
	return work, location, root, nil
}

type outputReadAdapter struct{ sourcefs.OutputFile }

func (file outputReadAdapter) Borrow(ctx context.Context, callback func(*os.File) error) error {
	return file.BorrowRead(ctx, callback)
}

func (preparer *SourceAnalysisInputPreparer) prepareRetained(
	ctx context.Context,
	repository retainedSourceAnalysisArtifactRepository,
	fence persistence.SourceAnalysisArtifactFence,
	work *persistence.SourceAnalysisWork,
	root *persistence.SourceRoot,
	outputPath string,
) (*SourceAnalysisPreparedInput, bool, error) {
	if err := preparer.verifyCurrentSourceVersion(ctx, work); err != nil {
		return nil, false, fmt.Errorf("prepare source analysis input: validate retained artifact source: %w", err)
	}
	binding, err := repository.GetBinding(ctx, work.ID)
	if err != nil {
		return nil, false, fmt.Errorf("prepare source analysis input: read retained artifact binding: %w", err)
	}
	artifact := binding
	if artifact == nil {
		registered, err := repository.ListRetained(ctx, work.ID)
		if err != nil {
			return nil, false, fmt.Errorf("prepare source analysis input: list retained artifacts: %w", err)
		}
		if len(registered) == 0 {
			return nil, false, nil
		}
		artifact = registered[0]
	}
	if artifact == nil {
		return nil, false, fmt.Errorf("prepare source analysis input: retained artifact registry returned an empty record")
	}
	if artifact.State == persistence.SourceAnalysisArtifactAcquiring {
		// Acquisition revalidates creator and borrower liveness before replacing
		// an interrupted copy; length alone never establishes readiness.
		return nil, false, nil
	}
	if artifact.State != persistence.SourceAnalysisArtifactReady {
		return nil, false, fmt.Errorf("prepare source analysis input: retained artifact is not ready")
	}
	bound, err := repository.BindRetained(ctx, artifact.ID, fence, outputPath)
	if err != nil {
		return nil, false, fmt.Errorf("prepare source analysis input: bind retained artifact: %w", err)
	}
	if bound == nil || bound.ID != artifact.ID || bound.WorkID != work.ID || bound.State != persistence.SourceAnalysisArtifactReady {
		return nil, false, fmt.Errorf("prepare source analysis input: retained artifact binding returned an invalid owner")
	}
	if !sourcefs.MatchesStagedArtifactPath(bound.RelativeOutputPath, root.ID, work.ID, artifact.ID, work.RelativePath) ||
		!fileversion.Same(bound.SourceSizeBytes, bound.SourceMtime, work.SizeBytes, work.Mtime) {
		return nil, false, fmt.Errorf("prepare source analysis input: retained artifact identity does not match current work")
	}
	staged := bound.StagedVersion()
	if !staged.Valid() || staged.SizeBytes != work.SizeBytes {
		return preparer.invalidateMissingRetained(ctx, repository, artifact.ID, fence)
	}

	pinnedRoot, err := preparer.sourceOpen.OpenRoot(ctx, outputPath)
	if err != nil {
		if isMissingSourceAnalysisArtifact(err) {
			return preparer.invalidateMissingRetained(ctx, repository, artifact.ID, fence)
		}
		return nil, false, fmt.Errorf("open retained managed output: %w", err)
	}
	file, err := sourcefs.OpenRegularAt(ctx, pinnedRoot, bound.RelativeOutputPath)
	if err != nil {
		_ = pinnedRoot.Close()
		if isMissingSourceAnalysisArtifact(err) {
			return preparer.invalidateMissingRetained(ctx, repository, artifact.ID, fence)
		}
		return nil, false, fmt.Errorf("open retained staged artifact: %w", err)
	}
	info, err := file.Stat(ctx)
	if err != nil {
		_ = file.Close()
		_ = pinnedRoot.Close()
		return nil, false, fmt.Errorf("stat retained staged artifact: %w", err)
	}
	if !staged.Matches(info) {
		_ = file.Close()
		_ = pinnedRoot.Close()
		return preparer.invalidateMissingRetained(ctx, repository, artifact.ID, fence)
	}
	if err := verifyOutputFileNamespace(ctx, preparer.sourceOpen, outputPath, bound.RelativeOutputPath, staged); err != nil {
		_ = file.Close()
		_ = pinnedRoot.Close()
		if isMissingSourceAnalysisArtifact(err) || errors.Is(err, sourcefs.ErrRegisteredArtifactChanged) {
			return preparer.invalidateMissingRetained(ctx, repository, artifact.ID, fence)
		}
		return nil, false, fmt.Errorf("verify retained artifact namespace: %w", err)
	}
	input := &SourceAnalysisPreparedInput{
		File: file, ServerPath: filepath.Join(outputPath, filepath.FromSlash(bound.RelativeOutputPath)),
		ArtifactID: &bound.ID, ArtifactVersion: staged,
		close: func() error { return errors.Join(file.Close(), pinnedRoot.Close()) },
	}
	input.validate = func(ctx context.Context) error {
		if err := preparer.verifyCurrentSourceVersion(ctx, work); err != nil {
			return err
		}
		current, err := file.Stat(ctx)
		if err != nil {
			return err
		}
		if !staged.Matches(current) {
			return fmt.Errorf("retained staged artifact changed")
		}
		return verifyOutputFileNamespace(ctx, preparer.sourceOpen, outputPath, bound.RelativeOutputPath, staged)
	}
	return input, true, nil
}

func (preparer *SourceAnalysisInputPreparer) verifyCurrentSourceVersion(ctx context.Context, work *persistence.SourceAnalysisWork) error {
	info, err := statRegularInCurrentNamespace(ctx, preparer.sourceOpen, work.InventoryPath, work.RelativePath)
	if err != nil {
		return sourceInputOpenError("stat source analysis input", err)
	}
	return checkSourceAnalysisVersion(ctx, work, info)
}

func (preparer *SourceAnalysisInputPreparer) invalidateMissingRetained(
	ctx context.Context,
	repository retainedSourceAnalysisArtifactRepository,
	artifactID uuid.UUID,
	fence persistence.SourceAnalysisArtifactFence,
) (*SourceAnalysisPreparedInput, bool, error) {
	if err := repository.InvalidateBinding(ctx, artifactID, fence); err != nil {
		return nil, false, fmt.Errorf("invalidate unavailable retained source analysis artifact: %w", err)
	}
	return nil, false, nil
}

func isMissingSourceAnalysisArtifact(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err)
}

func copySourceOnce(ctx context.Context, source sourcefs.RegularFile, destination sourcefs.OutputFile, expectedSize int64) (int64, error) {
	if expectedSize < 0 {
		return 0, fmt.Errorf("expected source size cannot be negative")
	}
	var total int64
	err := source.Borrow(ctx, func(file *os.File) error {
		buffer := make([]byte, sourceAnalysisCopyBufferSize)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if total == expectedSize {
				var extra [1]byte
				n, readErr := file.Read(extra[:])
				if n > 0 {
					return fmt.Errorf("source grew beyond expected size %d", expectedSize)
				}
				if errors.Is(readErr, io.EOF) {
					return nil
				}
				if readErr != nil {
					return readErr
				}
				continue
			}
			readBuffer := buffer
			remaining := expectedSize - total
			if int64(len(readBuffer)) > remaining {
				readBuffer = readBuffer[:remaining]
			}
			n, readErr := file.Read(readBuffer)
			if n > 0 {
				written := 0
				for written < n {
					count, writeErr := destination.Write(ctx, buffer[written:n])
					if count > 0 {
						written += count
						total += int64(count)
					}
					if writeErr != nil {
						return writeErr
					}
					if count == 0 {
						return io.ErrShortWrite
					}
				}
			}
			if errors.Is(readErr, io.EOF) {
				if total != expectedSize {
					return fmt.Errorf("source ended after %d bytes, expected %d", total, expectedSize)
				}
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	})
	return total, err
}

func (preparer *SourceAnalysisInputPreparer) verifySourceFileVersion(ctx context.Context, work *persistence.SourceAnalysisWork, held sourcefs.RegularFile) error {
	info, err := held.Stat(ctx)
	if err != nil {
		return err
	}
	if err := checkSourceAnalysisVersion(ctx, work, info); err != nil {
		return err
	}
	return preparer.verifyCurrentSourceVersion(ctx, work)
}

func checkSourceAnalysisVersion(ctx context.Context, work *persistence.SourceAnalysisWork, info fs.FileInfo) error {
	if info == nil || !info.Mode().IsRegular() {
		return sourcefs.ErrNotRegular
	}
	expected := fileversion.Stamp{SizeBytes: work.SizeBytes, MTime: work.Mtime}
	if !expected.Matches(info) {
		if _, valid := fileversion.Observe(info); !valid || !expected.Valid() {
			return deliverydiagnostic.WithFacts(ErrSourceAnalysisInputChanged, deliverydiagnostic.Facts{Reason: deliverydiagnostic.ReasonFileVersionUnavailable})
		}
		field := "source_mtime"
		if info.Size() != work.SizeBytes {
			field = "source_size"
		}
		return deliverydiagnostic.InputChange(ctx, ErrSourceAnalysisInputChanged, field, true, true, true)
	}
	return nil
}

func statRegularInCurrentNamespace(ctx context.Context, opener sourcefs.Opener, rootPath, relativePath string) (fs.FileInfo, error) {
	root, err := opener.OpenRoot(ctx, rootPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	current, err := sourcefs.OpenRegularAt(ctx, root, relativePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = current.Close() }()
	return current.Stat(ctx)
}

func verifyOutputFileNamespace(ctx context.Context, opener sourcefs.Opener, rootPath, relativePath string, expected fileversion.Stamp) error {
	info, err := statRegularInCurrentNamespace(ctx, opener, rootPath, relativePath)
	if err != nil {
		return err
	}
	if !expected.Matches(info) {
		return sourcefs.ErrRegisteredArtifactChanged
	}
	return nil
}

func sourceInputOpenError(action string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return errors.Join(ErrSourceAnalysisInputMissing, err)
	}
	return fmt.Errorf("%s: %w", action, err)
}
