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
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const sourceAnalysisCopyBufferSize = 128 * 1024

// ErrSourceAnalysisInputChanged identifies a confirmed source size or
// microsecond-precision mtime mismatch. Other source access failures remain
// ordinary errors so that they can be retried or diagnosed.
var ErrSourceAnalysisInputChanged = errors.New("source analysis input changed")

type sourceAnalysisInputRepository interface {
	GetSourceAnalysisInputSnapshot(context.Context, uuid.UUID) (*persistence.SourceAnalysisWork, *persistence.SourceLocation, *persistence.SourceRoot, error)
}

type sourceAnalysisArtifactRepository interface {
	Acquire(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence) (*persistence.SourceAnalysisArtifact, error)
	RecordFileWitness(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence, sourcefs.StagedFileWitness) error
	MarkReady(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence, int64) (*persistence.SourceAnalysisArtifact, error)
	ForgetUncreated(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence) error
}

type retainedSourceAnalysisArtifactRepository interface {
	GetBinding(context.Context, uuid.UUID) (*persistence.SourceAnalysisArtifact, error)
	ListRetained(context.Context, uuid.UUID) ([]*persistence.SourceAnalysisArtifact, error)
	BindRetained(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence) (*persistence.SourceAnalysisArtifact, error)
	InvalidateBinding(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence) error
}

type sourceAnalysisOutputDirectoryReader interface {
	GetWorkDirectory(context.Context) (string, bool, error)
}

// SourceAnalysisPreparedInput pins one source identity and, in staged mode, its
// completed owned copy. Close releases handles; artifact cleanup is separate.
type SourceAnalysisPreparedInput struct {
	File       sourcefs.RegularFile
	ServerPath string
	ArtifactID *uuid.UUID
	validate   func(context.Context) error
	close      func() error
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
	repository sourceAnalysisInputRepository
	artifacts  sourceAnalysisArtifactRepository
	settings   sourceAnalysisOutputDirectoryReader
	sourceOpen sourcefs.Opener
	outputOpen sourcefs.OutputOpener
	newID      func() uuid.UUID
}

func NewSourceAnalysisInputPreparer(repository sourceAnalysisInputRepository, artifacts sourceAnalysisArtifactRepository, settings sourceAnalysisOutputDirectoryReader, sourceOpen sourcefs.Opener, outputOpen sourcefs.OutputOpener) *SourceAnalysisInputPreparer {
	if sourceOpen == nil {
		sourceOpen = sourcefs.NewOpener()
	}
	if outputOpen == nil {
		outputOpen = sourcefs.NewOutputOpener()
	}
	return &SourceAnalysisInputPreparer{repository: repository, artifacts: artifacts, settings: settings, sourceOpen: sourceOpen, outputOpen: outputOpen, newID: uuid.New}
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
		return nil, fmt.Errorf("prepare source analysis input: source work identity is stale: %w", persistence.ErrSourceAnalysisStale)
	}
	if mode == "in_place" {
		pinnedRoot, openErr := preparer.sourceOpen.OpenRoot(ctx, work.InventoryPath)
		if openErr != nil {
			return nil, fmt.Errorf("open pinned inventory root: %w", openErr)
		}
		file, openErr := sourcefs.OpenRegularAt(ctx, pinnedRoot, work.RelativePath)
		if openErr != nil {
			_ = pinnedRoot.Close()
			return nil, fmt.Errorf("open pinned inventory file: %w", openErr)
		}
		info, statErr := file.Stat(ctx)
		if statErr != nil {
			_ = file.Close()
			_ = pinnedRoot.Close()
			return nil, fmt.Errorf("stat source analysis input: %w", statErr)
		}
		if sourceIdentityMismatch(info, work.SizeBytes, work.Mtime) {
			_ = file.Close()
			_ = pinnedRoot.Close()
			return nil, ErrSourceAnalysisInputChanged
		}
		if info == nil || !info.Mode().IsRegular() {
			_ = file.Close()
			_ = pinnedRoot.Close()
			return nil, fmt.Errorf("source analysis input is not a regular file")
		}
		input := &SourceAnalysisPreparedInput{File: file, ServerPath: filepath.Join(work.InventoryPath, filepath.FromSlash(work.RelativePath))}
		input.validate = func(ctx context.Context) error {
			current, err := file.Stat(ctx)
			if err != nil {
				return err
			}
			if sourceIdentityMismatch(current, work.SizeBytes, work.Mtime) {
				return ErrSourceAnalysisInputChanged
			}
			if current == nil || !current.Mode().IsRegular() {
				return fmt.Errorf("source analysis input is not a regular file")
			}
			if err := verifySourceNamespace(ctx, preparer.sourceOpen, pinnedRoot, work.InventoryPath); err != nil {
				return err
			}
			return verifySourceFileNamespace(ctx, pinnedRoot, work.RelativePath, current)
		}
		input.close = func() error { return errors.Join(file.Close(), pinnedRoot.Close()) }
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
	artifact, err := preparer.artifacts.Acquire(ctx, artifactID, fence)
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
		if forgetErr := preparer.artifacts.ForgetUncreated(ctx, artifactID, fence); forgetErr != nil {
			return errors.Join(primary, fmt.Errorf("forget uncreated source analysis artifact: %w", forgetErr))
		}
		return primary
	}
	outputRoot, err := preparer.outputOpen.OpenRoot(ctx, outputPath)
	if err != nil {
		return nil, forgetUncreated(fmt.Errorf("open managed output directory: %w", err))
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
	for _, part := range []string{"analysis", "staging", root.ID.String(), work.ID.String()} {
		next, openErr := currentDir.OpenOrCreateDir(ctx, part)
		if openErr != nil {
			_ = closeDirs()
			return nil, forgetUncreated(fmt.Errorf("create staged output directory: %w", openErr))
		}
		ownedDirs = append(ownedDirs, next)
		currentDir = next
	}
	outputFile, err := currentDir.CreateExclusive(ctx, filepath.Base(filepath.FromSlash(artifact.RelativeOutputPath)))
	if err != nil {
		_ = closeDirs()
		createErr := fmt.Errorf("create staged output file exclusively: %w", err)
		if errors.Is(err, fs.ErrExist) || os.IsExist(err) {
			return nil, forgetUncreated(createErr)
		}
		// A platform adapter can fail after the exclusive create has taken effect
		// (for example while validating the new handle). Without a returned handle
		// we cannot prove the path is absent, so preserve its ownership row.
		return nil, createErr
	}
	created := true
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
	failCreated := func(primary error) (*SourceAnalysisPreparedInput, error) {
		if created {
			_ = closeEverything()
		}
		return nil, primary
	}
	var witness sourcefs.StagedFileWitness
	err = outputFile.BorrowRead(ctx, func(file *os.File) error {
		var readErr error
		witness, readErr = sourcefs.ReadStagedFileWitness(file)
		return readErr
	})
	if err == nil {
		if err := preparer.artifacts.RecordFileWitness(ctx, artifactID, fence, witness); err != nil {
			return failCreated(fmt.Errorf("record exclusively created staged file: %w", err))
		}
	} else if !errors.Is(err, sourcefs.ErrStagedWitnessUnavailable) {
		return failCreated(fmt.Errorf("identify exclusively created staged file: %w", err))
	}

	sourceRoot, err = preparer.sourceOpen.OpenRoot(ctx, work.InventoryPath)
	if err != nil {
		return failCreated(fmt.Errorf("open pinned inventory root: %w", err))
	}
	sourceFile, err = sourcefs.OpenRegularAt(ctx, sourceRoot, work.RelativePath)
	if err != nil {
		return failCreated(fmt.Errorf("open pinned inventory file: %w", err))
	}
	before, err := sourceFile.Stat(ctx)
	if err != nil {
		return failCreated(fmt.Errorf("stat source before copy: %w", err))
	}
	if sourceIdentityMismatch(before, work.SizeBytes, work.Mtime) {
		return failCreated(ErrSourceAnalysisInputChanged)
	}
	if before == nil || !before.Mode().IsRegular() {
		return failCreated(fmt.Errorf("source analysis input is not a regular file"))
	}
	if err := verifySourceNamespace(ctx, preparer.sourceOpen, sourceRoot, work.InventoryPath); err != nil {
		return failCreated(fmt.Errorf("verify inventory namespace before copy: %w", err))
	}
	copied, err := copySourceOnce(ctx, sourceFile, outputFile, work.SizeBytes)
	if err != nil {
		if ctx.Err() == nil {
			if current, statErr := sourceFile.Stat(ctx); statErr == nil && sourceIdentityMismatch(current, work.SizeBytes, work.Mtime) {
				err = errors.Join(err, ErrSourceAnalysisInputChanged)
			}
		}
		return failCreated(fmt.Errorf("copy source into staged artifact: %w", err))
	}
	if err := outputFile.Sync(ctx); err != nil {
		return failCreated(fmt.Errorf("sync staged source artifact: %w", err))
	}
	after, err := sourceFile.Stat(ctx)
	if err != nil {
		return failCreated(fmt.Errorf("stat source after copy: %w", err))
	}
	if sourceIdentityMismatch(after, work.SizeBytes, work.Mtime) {
		return failCreated(ErrSourceAnalysisInputChanged)
	}
	if after == nil || !after.Mode().IsRegular() {
		return failCreated(fmt.Errorf("source analysis input is not a regular file"))
	}
	if copied != work.SizeBytes {
		return failCreated(fmt.Errorf("staged source copy has an unexpected size"))
	}
	destinationInfo, err := outputFile.Stat(ctx)
	if err != nil {
		return failCreated(fmt.Errorf("stat staged source artifact: %w", err))
	}
	if destinationInfo == nil || !destinationInfo.Mode().IsRegular() || destinationInfo.Size() != work.SizeBytes {
		return failCreated(fmt.Errorf("staged source artifact has an unexpected size or type"))
	}
	destinationMtime := fileversion.NormalizeMTime(destinationInfo.ModTime())
	if destinationMtime.IsZero() {
		return failCreated(fmt.Errorf("staged source artifact version is unavailable"))
	}
	if err := verifySourceNamespace(ctx, preparer.sourceOpen, sourceRoot, work.InventoryPath); err != nil {
		return failCreated(fmt.Errorf("verify inventory namespace after copy: %w", err))
	}
	if err := verifySourceFileNamespace(ctx, sourceRoot, work.RelativePath, after); err != nil {
		return failCreated(fmt.Errorf("verify inventory file namespace after copy: %w", err))
	}
	if err := outputRoot.Verify(ctx); err != nil {
		return failCreated(fmt.Errorf("verify managed output namespace after copy: %w", err))
	}
	currentOutput, hasOutput, err := preparer.settings.GetWorkDirectory(ctx)
	if err != nil {
		return failCreated(fmt.Errorf("re-read managed output directory: %w", err))
	}
	if hasOutput && currentOutput != "" {
		currentNamespace, openErr := preparer.outputOpen.OpenRoot(ctx, currentOutput)
		if openErr != nil {
			return failCreated(fmt.Errorf("verify current managed output path: %w", openErr))
		}
		_ = currentNamespace.Close()
	}
	if !hasOutput || currentOutput != outputPath {
		return failCreated(fmt.Errorf("managed output directory changed during staged copy"))
	}
	if err := verifyOutputNamespace(ctx, preparer.outputOpen, outputRoot, outputPath); err != nil {
		return failCreated(fmt.Errorf("verify managed output path after copy: %w", err))
	}
	if err := verifyOutputFileNamespace(ctx, preparer.sourceOpen, outputPath, artifact.RelativeOutputPath, destinationInfo); err != nil {
		return failCreated(fmt.Errorf("verify staged artifact namespace after copy: %w", err))
	}
	readyArtifact, err := preparer.artifacts.MarkReady(ctx, artifactID, fence, copied)
	if err != nil {
		return failCreated(fmt.Errorf("mark staged source artifact ready: %w", err))
	}
	if readyArtifact == nil || readyArtifact.ID != artifactID || readyArtifact.WorkID != work.ID || readyArtifact.State != persistence.SourceAnalysisArtifactReady ||
		readyArtifact.RelativeOutputPath != artifact.RelativeOutputPath ||
		!fileversion.Same(readyArtifact.SourceSizeBytes, readyArtifact.SourceMtime, work.SizeBytes, work.Mtime) ||
		readyArtifact.OwnerOperationID != fence.OperationID || readyArtifact.OwnerOperationAttempt != fence.OperationAttempt || readyArtifact.OwnerJobID != fence.JobID {
		return failCreated(fmt.Errorf("mark staged source artifact ready returned an invalid owner"))
	}
	created = false
	input := &SourceAnalysisPreparedInput{File: outputReadAdapter{OutputFile: outputFile}, ServerPath: filepath.Join(outputPath, filepath.FromSlash(artifact.RelativeOutputPath)), ArtifactID: &artifactID, close: closeEverything}
	input.validate = func(ctx context.Context) error {
		current, err := sourceFile.Stat(ctx)
		if err != nil {
			return err
		}
		if sourceIdentityMismatch(current, work.SizeBytes, work.Mtime) {
			return ErrSourceAnalysisInputChanged
		}
		if current == nil || !current.Mode().IsRegular() {
			return fmt.Errorf("source analysis input is not a regular file")
		}
		if err := verifySourceNamespace(ctx, preparer.sourceOpen, sourceRoot, work.InventoryPath); err != nil {
			return err
		}
		if err := verifySourceFileNamespace(ctx, sourceRoot, work.RelativePath, current); err != nil {
			return err
		}
		outputInfo, err := outputFile.Stat(ctx)
		if err != nil {
			return err
		}
		if sourceIdentityMismatch(outputInfo, work.SizeBytes, destinationMtime) ||
			!outputInfo.Mode().IsRegular() || !os.SameFile(destinationInfo, outputInfo) {
			return fmt.Errorf("staged source artifact changed")
		}
		if err := outputRoot.Verify(ctx); err != nil {
			return err
		}
		if err := verifyOutputNamespace(ctx, preparer.outputOpen, outputRoot, outputPath); err != nil {
			return err
		}
		return verifyOutputFileNamespace(ctx, preparer.sourceOpen, outputPath, artifact.RelativeOutputPath, destinationInfo)
	}
	return input, nil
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
	if err := preparer.validateRetainedSource(ctx, work); err != nil {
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
	bound, err := repository.BindRetained(ctx, artifact.ID, fence)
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
	if bound.FileWitness == nil || !bound.FileWitness.Valid() {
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
	if info == nil || !info.Mode().IsRegular() || info.Size() != work.SizeBytes {
		_ = file.Close()
		_ = pinnedRoot.Close()
		return preparer.invalidateMissingRetained(ctx, repository, artifact.ID, fence)
	}
	stagedMtime := fileversion.NormalizeMTime(info.ModTime())
	if stagedMtime.IsZero() {
		_ = file.Close()
		_ = pinnedRoot.Close()
		return nil, false, fmt.Errorf("retained staged artifact version is unavailable")
	}
	if err := file.Borrow(ctx, func(opened *os.File) error {
		actual, err := sourcefs.ReadStagedFileWitness(opened)
		if err == nil && actual != *bound.FileWitness {
			return sourcefs.ErrRegisteredArtifactChanged
		}
		return err
	}); err != nil {
		_ = file.Close()
		_ = pinnedRoot.Close()
		if errors.Is(err, sourcefs.ErrRegisteredArtifactChanged) || errors.Is(err, sourcefs.ErrStagedWitnessUnavailable) {
			return preparer.invalidateMissingRetained(ctx, repository, artifact.ID, fence)
		}
		return nil, false, fmt.Errorf("verify retained staged artifact identity: %w", err)
	}
	if err := verifyOutputFileNamespace(ctx, preparer.sourceOpen, outputPath, bound.RelativeOutputPath, info); err != nil {
		_ = file.Close()
		_ = pinnedRoot.Close()
		if isMissingSourceAnalysisArtifact(err) {
			return preparer.invalidateMissingRetained(ctx, repository, artifact.ID, fence)
		}
		return nil, false, fmt.Errorf("verify retained artifact namespace: %w", err)
	}
	input := &SourceAnalysisPreparedInput{
		File: file, ServerPath: filepath.Join(outputPath, filepath.FromSlash(bound.RelativeOutputPath)),
		ArtifactID: &bound.ID,
		close:      func() error { return errors.Join(file.Close(), pinnedRoot.Close()) },
	}
	input.validate = func(ctx context.Context) error {
		if err := preparer.validateRetainedSource(ctx, work); err != nil {
			return err
		}
		current, err := file.Stat(ctx)
		if err != nil {
			return err
		}
		if sourceIdentityMismatch(current, work.SizeBytes, stagedMtime) ||
			!current.Mode().IsRegular() || !os.SameFile(info, current) {
			return fmt.Errorf("retained staged artifact changed")
		}
		return verifyOutputFileNamespace(ctx, preparer.sourceOpen, outputPath, bound.RelativeOutputPath, info)
	}
	return input, true, nil
}

func (preparer *SourceAnalysisInputPreparer) validateRetainedSource(ctx context.Context, work *persistence.SourceAnalysisWork) error {
	pinnedRoot, err := preparer.sourceOpen.OpenRoot(ctx, work.InventoryPath)
	if err != nil {
		return fmt.Errorf("open pinned inventory root: %w", err)
	}
	defer func() { _ = pinnedRoot.Close() }()
	file, err := sourcefs.OpenRegularAt(ctx, pinnedRoot, work.RelativePath)
	if err != nil {
		return fmt.Errorf("open pinned inventory file: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat(ctx)
	if err != nil {
		return fmt.Errorf("stat source analysis input: %w", err)
	}
	if sourceIdentityMismatch(info, work.SizeBytes, work.Mtime) {
		return ErrSourceAnalysisInputChanged
	}
	if info == nil || !info.Mode().IsRegular() {
		return fmt.Errorf("source analysis input is not a regular file")
	}
	if err := verifySourceNamespace(ctx, preparer.sourceOpen, pinnedRoot, work.InventoryPath); err != nil {
		return err
	}
	return verifySourceFileNamespace(ctx, pinnedRoot, work.RelativePath, info)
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

func sourceIdentityMismatch(info os.FileInfo, size int64, mtime time.Time) bool {
	return info == nil || !fileversion.Same(info.Size(), info.ModTime(), size, mtime)
}

func verifySourceNamespace(ctx context.Context, opener sourcefs.Opener, pinned sourcefs.Directory, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pinnedInfo, err := pinned.Stat(ctx)
	if err != nil {
		return err
	}
	fresh, err := opener.OpenRoot(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = fresh.Close() }()
	freshInfo, err := fresh.Stat(ctx)
	if err != nil {
		return err
	}
	if !os.SameFile(pinnedInfo, freshInfo) {
		return fmt.Errorf("inventory root namespace changed")
	}
	return nil
}

func verifySourceFileNamespace(ctx context.Context, root sourcefs.Directory, relativePath string, expected os.FileInfo) error {
	current, err := sourcefs.OpenRegularAt(ctx, root, relativePath)
	if err != nil {
		return err
	}
	defer func() { _ = current.Close() }()
	currentInfo, err := current.Stat(ctx)
	if err != nil {
		return err
	}
	if sourceIdentityMismatch(currentInfo, expected.Size(), expected.ModTime()) {
		return ErrSourceAnalysisInputChanged
	}
	if !os.SameFile(expected, currentInfo) {
		return fmt.Errorf("inventory file namespace changed")
	}
	return nil
}

func verifyOutputFileNamespace(ctx context.Context, opener sourcefs.Opener, rootPath, relativePath string, expected os.FileInfo) error {
	root, err := opener.OpenRoot(ctx, rootPath)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	current, err := sourcefs.OpenRegularAt(ctx, root, relativePath)
	if err != nil {
		return err
	}
	defer func() { _ = current.Close() }()
	currentInfo, err := current.Stat(ctx)
	if err != nil {
		return err
	}
	if sourceIdentityMismatch(currentInfo, expected.Size(), expected.ModTime()) ||
		!currentInfo.Mode().IsRegular() || !os.SameFile(expected, currentInfo) {
		return fmt.Errorf("staged artifact namespace changed")
	}
	return nil
}

func verifyOutputNamespace(ctx context.Context, opener sourcefs.OutputOpener, pinned sourcefs.OutputDirectory, path string) error {
	fresh, err := opener.OpenRoot(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = fresh.Close() }()
	pinnedInfo, err := pinned.Stat(ctx)
	if err != nil {
		return err
	}
	if err := pinned.Verify(ctx); err != nil {
		return err
	}
	if err := fresh.Verify(ctx); err != nil {
		return err
	}
	freshInfo, err := fresh.Stat(ctx)
	if err != nil {
		return err
	}
	if !os.SameFile(pinnedInfo, freshInfo) {
		return fmt.Errorf("managed output namespace changed")
	}
	return nil
}
