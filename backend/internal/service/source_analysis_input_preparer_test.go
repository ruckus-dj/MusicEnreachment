package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestSourceAnalysisInputPreparerCopiesOneBorrowedSourceAndClosesWithoutDeleting(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	sourceTime := time.Unix(1_000_000, 0)
	if err := os.Chtimes(filepath.Join(fixture.sourcePath, "audio.bin"), sourceTime, sourceTime); err != nil {
		t.Fatal(err)
	}
	fixture.work.Mtime, fixture.location.Mtime, fixture.artifacts.mtime = sourceTime, sourceTime, sourceTime
	input, err := fixture.preparer.Prepare(context.Background(), fixture.fence)
	if err != nil {
		t.Fatal(err)
	}
	if fixture.source.borrowCount != 1 {
		t.Fatalf("source borrowed %d times, want exactly one", fixture.source.borrowCount)
	}
	if fixture.artifacts.readyCalls != 1 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("artifact transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if err := input.Validate(context.Background()); err != nil {
		t.Fatalf("Validate staged input: %v", err)
	}
	info, err := input.File.Stat(t.Context())
	if err != nil || !input.ArtifactVersion.Matches(info) || fileversion.SameMTime(input.ArtifactVersion.MTime, fixture.work.Mtime) {
		t.Fatalf("staged version = %+v, want the actual staged observation distinct from source mtime: %v", input.ArtifactVersion, err)
	}
	if filepath.Base(input.ServerPath) != fixture.artifactID.String()+".bin" {
		t.Fatalf("unexpected transient server path %q", input.ServerPath)
	}
	if err := input.File.Borrow(context.Background(), func(file *os.File) error {
		copied, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		if string(copied) != fixture.contents {
			t.Fatalf("staged bytes differ from source")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(input.ServerPath); err != nil {
		t.Fatalf("Close removed staged artifact: %v", err)
	}
}

func TestSourceAnalysisInputPreparerRejectsSameSizeArtifactWithChangedMtime(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	ctx := t.Context()
	input, err := fixture.preparer.Prepare(ctx, fixture.fence)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := input.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := os.Stat(input.ServerPath)
	if err != nil {
		t.Fatal(err)
	}
	changed := info.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(input.ServerPath, changed, changed); err != nil {
		t.Fatal(err)
	}
	if err := input.Validate(ctx); err == nil || !strings.Contains(err.Error(), "staged source artifact changed") {
		t.Fatalf("Validate with changed artifact mtime = %v", err)
	}
}

func TestSourceAnalysisInputPreparerReusesReadyArtifactWithoutBorrowingSource(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	artifact := &persistence.SourceAnalysisArtifact{
		ID: fixture.artifactID, WorkID: fixture.work.ID,
		RelativeOutputPath: fixture.artifactPath(fixture.artifactID),
		SourceSizeBytes:    fixture.work.SizeBytes, SourceMtime: fixture.work.Mtime,
		OwnerOperationID: uuid.New(), OwnerOperationAttempt: 1, OwnerJobID: 70, State: persistence.SourceAnalysisArtifactReady,
	}
	if err := os.MkdirAll(filepath.Dir(fixture.finalPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.finalPath(), []byte(fixture.contents), 0o600); err != nil {
		t.Fatal(err)
	}
	staged := observeAnalysisTestArtifact(t, fixture.finalPath())
	artifact.StagedSizeBytes, artifact.StagedMtime = &staged.SizeBytes, &staged.MTime
	fixture.artifacts.binding = artifact

	input, err := fixture.preparer.Prepare(context.Background(), fixture.fence)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	if input.ArtifactID == nil || *input.ArtifactID != fixture.artifactID {
		t.Fatalf("prepared artifact = %v, want retained %s", input.ArtifactID, fixture.artifactID)
	}
	if fixture.source.borrowCount != 0 || fixture.artifacts.acquireCalls != 0 || fixture.artifacts.readyCalls != 0 {
		t.Fatalf("retained artifact was recopied: source borrows=%d acquire=%d ready=%d", fixture.source.borrowCount, fixture.artifacts.acquireCalls, fixture.artifacts.readyCalls)
	}
	if err := input.Validate(context.Background()); err != nil {
		t.Fatalf("validate retained artifact: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fixture.sourcePath, "audio.bin"), []byte("changed source identity"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := input.Validate(context.Background()); !errors.Is(err, ErrSourceAnalysisInputChanged) {
		t.Fatalf("validate retained artifact after source changed = %v, want confirmed input change", err)
	}
}

func TestSourceAnalysisInputPreparerDoesNotOpenRetainedArtifactAfterBindRejection(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	if err := os.MkdirAll(filepath.Dir(fixture.finalPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.finalPath(), []byte(fixture.contents), 0o600); err != nil {
		t.Fatal(err)
	}
	staged := observeAnalysisTestArtifact(t, fixture.finalPath())
	fixture.artifacts.binding = &persistence.SourceAnalysisArtifact{
		ID: fixture.artifactID, WorkID: fixture.work.ID,
		RelativeOutputPath: fixture.artifactPath(fixture.artifactID),
		SourceSizeBytes:    fixture.work.SizeBytes, SourceMtime: fixture.work.Mtime,
		StagedSizeBytes: &staged.SizeBytes, StagedMtime: &staged.MTime,
		State: persistence.SourceAnalysisArtifactReady,
	}
	// Reject the bind as if the configured work directory changed while the
	// delivery was being prepared. Source validation may open the source first.
	fixture.artifacts.workDirectory = filepath.Join(fixture.temp, "changed-work-root")
	input, err := fixture.preparer.Prepare(t.Context(), fixture.fence)
	if input != nil {
		_ = input.Close()
		t.Fatal("Prepare returned an input after retained binding rejection")
	}
	if err == nil || !strings.Contains(err.Error(), "bind retained artifact") {
		t.Fatalf("Prepare error = %v, want retained binding rejection", err)
	}
	if fixture.artifacts.bindCalls != 1 || fixture.source.otherRootOpens != 0 ||
		fixture.artifacts.acquireCalls != 0 || fixture.artifacts.invalidateCalls != 0 {
		t.Fatalf("rejected bind: bind=%d non-source root opens=%d acquire=%d invalidate=%d",
			fixture.artifacts.bindCalls, fixture.source.otherRootOpens, fixture.artifacts.acquireCalls, fixture.artifacts.invalidateCalls)
	}
}

func TestSourceAnalysisInputPreparerInvalidatesUnversionedBindingAndAcquiresFreshArtifact(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	old := &persistence.SourceAnalysisArtifact{
		ID: fixture.artifactID, WorkID: fixture.work.ID,
		RelativeOutputPath: fixture.artifactPath(fixture.artifactID),
		SourceSizeBytes:    fixture.work.SizeBytes, SourceMtime: fixture.work.Mtime,
		OwnerOperationID: uuid.New(), OwnerOperationAttempt: 1, OwnerJobID: 70, State: persistence.SourceAnalysisArtifactReady,
	}
	fixture.artifacts.binding = old
	if err := os.MkdirAll(filepath.Dir(fixture.finalPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.finalPath(), []byte(fixture.contents), 0o600); err != nil {
		t.Fatal(err)
	}
	newID := uuid.New()
	fixture.artifacts.artifactID = newID
	fixture.preparer.newID = func() uuid.UUID { return newID }
	input, err := fixture.preparer.Prepare(context.Background(), fixture.fence)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	if input.ArtifactID == nil || *input.ArtifactID != newID {
		t.Fatalf("prepared artifact = %v, want fresh acquisition %s", input.ArtifactID, newID)
	}
	if fixture.artifacts.invalidateCalls != 1 || fixture.artifacts.binding != old {
		t.Fatalf("missing artifact invalidation: calls=%d old binding preserved=%t", fixture.artifacts.invalidateCalls, fixture.artifacts.binding == old)
	}
	if fixture.artifacts.acquireCalls != 1 || fixture.artifacts.readyCalls != 1 {
		t.Fatalf("fresh acquisition transitions: acquire=%d ready=%d", fixture.artifacts.acquireCalls, fixture.artifacts.readyCalls)
	}
	if got, err := os.ReadFile(fixture.finalPath()); err != nil || string(got) != fixture.contents {
		t.Fatalf("legacy unversioned artifact not retained: %q, %v", got, err)
	}
}

func TestSourceAnalysisInputPreparerRejectsSameSizeReplacementOfRetainedArtifact(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	stagedPath := fixture.finalPath()
	if err := os.MkdirAll(filepath.Dir(stagedPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedPath, []byte(fixture.contents), 0o600); err != nil {
		t.Fatal(err)
	}
	staged := observeAnalysisTestArtifact(t, stagedPath)
	if err := os.Rename(stagedPath, stagedPath+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedPath, []byte(fixture.contents), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := staged.MTime.Add(2 * time.Second)
	if err := os.Chtimes(stagedPath, changed, changed); err != nil {
		t.Fatal(err)
	}
	fixture.artifacts.binding = &persistence.SourceAnalysisArtifact{
		ID: fixture.artifactID, WorkID: fixture.work.ID, StagedSizeBytes: &staged.SizeBytes, StagedMtime: &staged.MTime,
		RelativeOutputPath: fixture.artifactPath(fixture.artifactID),
		SourceSizeBytes:    fixture.work.SizeBytes, SourceMtime: fixture.work.Mtime,
		OwnerOperationID: uuid.New(), OwnerOperationAttempt: 1, OwnerJobID: 70, State: persistence.SourceAnalysisArtifactReady,
	}
	newID := uuid.New()
	fixture.artifacts.artifactID = newID
	fixture.preparer.newID = func() uuid.UUID { return newID }
	input, err := fixture.preparer.Prepare(t.Context(), fixture.fence)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	if fixture.artifacts.invalidateCalls != 1 || input.ArtifactID == nil || *input.ArtifactID != newID {
		t.Fatalf("replaced artifact was reused: invalidations=%d input=%+v", fixture.artifacts.invalidateCalls, input)
	}
	if _, err := os.Stat(stagedPath); err != nil {
		t.Fatalf("analysis changed the unowned replacement: %v", err)
	}
}

func observeAnalysisTestArtifact(t *testing.T, path string) fileversion.Stamp {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	staged, ok := fileversion.Observe(info)
	if err != nil || !ok {
		t.Fatalf("observe staged file: %v", err)
	}
	return staged
}

func TestSourceAnalysisInputPreparerReplacesStaleAcquiringBindingAfterCrash(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	// A crash left an interrupted acquiring copy registered as the work binding.
	// Even though the abandoned file is full length, acquiring is never treated
	// as ready from length alone: the preparer must acquire a fresh artifact.
	staleID := uuid.New()
	stale := &persistence.SourceAnalysisArtifact{
		ID: staleID, WorkID: fixture.work.ID,
		RelativeOutputPath: fixture.artifactPath(staleID),
		SourceSizeBytes:    fixture.work.SizeBytes, SourceMtime: fixture.work.Mtime,
		OwnerOperationID: uuid.New(), OwnerOperationAttempt: 1, OwnerJobID: 70, State: persistence.SourceAnalysisArtifactAcquiring,
	}
	fixture.artifacts.binding = stale
	stalePath := filepath.Join(fixture.workPath, filepath.FromSlash(fixture.artifactPath(staleID)))
	if err := os.MkdirAll(filepath.Dir(stalePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stalePath, []byte(fixture.contents), 0o600); err != nil {
		t.Fatal(err)
	}

	input, err := fixture.preparer.Prepare(context.Background(), fixture.fence)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	if input.ArtifactID == nil || *input.ArtifactID != fixture.artifactID {
		t.Fatalf("prepared artifact = %v, want fresh acquisition %s", input.ArtifactID, fixture.artifactID)
	}
	if fixture.artifacts.bindCalls != 0 || fixture.artifacts.acquireCalls != 1 || fixture.artifacts.readyCalls != 1 {
		t.Fatalf("stale acquiring transitions: bind=%d acquire=%d ready=%d", fixture.artifacts.bindCalls, fixture.artifacts.acquireCalls, fixture.artifacts.readyCalls)
	}
	if fixture.artifacts.binding != stale {
		t.Fatalf("stale acquiring binding row was replaced")
	}
	got, err := os.ReadFile(stalePath)
	if err != nil || string(got) != fixture.contents {
		t.Fatalf("stale acquiring bytes were not preserved: error=%v", err)
	}
	if info, err := os.Stat(fixture.finalPath()); err != nil || info.Size() != fixture.work.SizeBytes {
		t.Fatalf("fresh artifact not written full size: info=%v error=%v", info, err)
	}
}

func TestSourceAnalysisInputPreparerDoesNotReuseReadyArtifactAfterSourceChanges(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	artifact := &persistence.SourceAnalysisArtifact{
		ID: fixture.artifactID, WorkID: fixture.work.ID,
		RelativeOutputPath: fixture.artifactPath(fixture.artifactID),
		SourceSizeBytes:    fixture.work.SizeBytes, SourceMtime: fixture.work.Mtime,
		OwnerOperationID: uuid.New(), OwnerOperationAttempt: 1, OwnerJobID: 70, State: persistence.SourceAnalysisArtifactReady,
	}
	if err := os.MkdirAll(filepath.Dir(fixture.finalPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.finalPath(), []byte(fixture.contents), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.artifacts.binding = artifact
	path := filepath.Join(fixture.sourcePath, "audio.bin")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); err == nil {
		t.Fatal("Prepare reused retained artifact after source identity changed")
	}
	if fixture.artifacts.bindCalls != 0 || fixture.artifacts.acquireCalls != 0 || fixture.source.borrowCount != 0 {
		t.Fatalf("stale retained artifact was used: bind=%d acquire=%d source borrows=%d", fixture.artifacts.bindCalls, fixture.artifacts.acquireCalls, fixture.source.borrowCount)
	}
}

func TestSourceAnalysisInputPreparerRejectsInvalidatedWorkBeforeFileIO(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	invalidatedAt := time.Now().UTC()
	fixture.work.InvalidatedAt = &invalidatedAt
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("Prepare invalidated work error = %v, want ErrSourceAnalysisStale", err)
	}
	if fixture.source.borrowCount != 0 || fixture.artifacts.acquireCalls != 0 || fixture.artifacts.readyCalls != 0 {
		t.Fatalf("invalidated work performed IO: borrows=%d acquire=%d ready=%d", fixture.source.borrowCount, fixture.artifacts.acquireCalls, fixture.artifacts.readyCalls)
	}
}

func TestSourceAnalysisInputPreparerRejectsNonCurrentWorkBeforeFileIO(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	successor := uuid.New()
	fixture.work.CurrentLocationID = &successor
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("Prepare non-current work error = %v, want ErrSourceAnalysisStale", err)
	}
	if fixture.source.borrowCount != 0 || fixture.artifacts.acquireCalls != 0 || fixture.artifacts.readyCalls != 0 {
		t.Fatalf("non-current work performed IO: borrows=%d acquire=%d ready=%d", fixture.source.borrowCount, fixture.artifacts.acquireCalls, fixture.artifacts.readyCalls)
	}
}

func TestSourceAnalysisInputPreparerDoesNotCreatePathAfterRejectedRegistration(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	fixture.artifacts.workDirectory = filepath.Join(fixture.temp, "changed-work-root")
	if _, err := fixture.preparer.Prepare(t.Context(), fixture.fence); err == nil {
		t.Fatal("expected rejection after the registered work root changed")
	}
	entries, err := os.ReadDir(fixture.workPath)
	if err != nil || len(entries) != 0 || fixture.artifacts.acquireCalls != 1 || fixture.source.borrowCount != 0 {
		t.Fatalf("rejected registration used the stale workspace: entries=%v err=%v acquire=%d borrows=%d",
			entries, err, fixture.artifacts.acquireCalls, fixture.source.borrowCount)
	}
}

func TestSourceAnalysisInputPreparerUsesExecutionModeInsteadOfCurrentRootMode(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	// The current root is staged, but this already-running execution was pinned
	// as in-place; its selected mode must not be redirected by the root edit.
	input, err := fixture.preparer.PrepareMode(context.Background(), fixture.fence, "in_place")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	if input.ArtifactID != nil || input.ServerPath != filepath.Join(fixture.sourcePath, "audio.bin") {
		t.Fatalf("in-place input was redirected: artifact=%v path=%q", input.ArtifactID, input.ServerPath)
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("in-place execution acquired staged artifact: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if err := input.Validate(context.Background()); err != nil {
		t.Fatalf("Validate in-place input: %v", err)
	}
}

func TestSourceAnalysisInputPreparerRemovesPartialArtifactAfterWriteFailure(t *testing.T) {
	writeErr := errors.New("no space left on device")
	fixture := newInputPreparerFixture(t, func(file sourcefs.OutputFile) sourcefs.OutputFile {
		return &failingOutputFile{OutputFile: file, after: 37, err: writeErr}
	})
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); !errors.Is(err, writeErr) {
		t.Fatalf("Prepare error = %v, want write failure", err)
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("partial copy transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial owned artifact was not removed: %v", err)
	}
}

func TestSourceAnalysisInputPreparerRemovesArtifactAfterSyncFailure(t *testing.T) {
	syncErr := errors.New("sync failed")
	fixture := newInputPreparerFixture(t, func(file sourcefs.OutputFile) sourcefs.OutputFile {
		return &syncFailingOutputFile{OutputFile: file, err: syncErr}
	})
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); !errors.Is(err, syncErr) {
		t.Fatalf("Prepare error = %v, want sync failure", err)
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("sync failure transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("artifact was not removed after sync failure: %v", err)
	}
}

func TestSourceAnalysisInputPreparerCancellationDuringCopyRemovesOwnedArtifact(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	fixture.preparer.outputOpen = wrappingOutputOpener{OutputOpener: sourcefs.NewOutputOpener(), wrap: func(file sourcefs.OutputFile) sourcefs.OutputFile {
		return &mutatingOutputFile{OutputFile: file, mutate: func() error { cancel(); return nil }}
	}}
	if _, err := fixture.preparer.Prepare(ctx, fixture.fence); !errors.Is(err, context.Canceled) {
		t.Fatalf("Prepare error = %v, want context cancellation", err)
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("canceled copy transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("artifact was not removed after cancellation: %v", err)
	}
}

func TestSourceAnalysisInputPreparerCancellationDuringCopyPreservesReplacement(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := fixture.finalPath()
	moved := path + ".moved"
	const foreign = "foreign replacement bytes"
	fixture.preparer.outputOpen = wrappingOutputOpener{OutputOpener: sourcefs.NewOutputOpener(), wrap: func(file sourcefs.OutputFile) sourcefs.OutputFile {
		return &mutatingOutputFile{OutputFile: file, mutate: func() error {
			// Give the moved partial copy the same length as the replacement.
			if _, err := file.Write(ctx, make([]byte, len(foreign))); err != nil {
				return err
			}
			if err := os.Rename(path, moved); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte(foreign), 0o600); err != nil {
				return err
			}
			changed := time.Unix(1_000_000, 0)
			if err := os.Chtimes(path, changed, changed); err != nil {
				return err
			}
			cancel()
			return nil
		}}
	}}
	if _, err := fixture.preparer.Prepare(ctx, fixture.fence); !errors.Is(err, context.Canceled) {
		t.Fatalf("Prepare error = %v, want context cancellation", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != foreign {
		t.Fatalf("replacement bytes changed: %q, error=%v", got, err)
	}
	if _, err := os.Stat(moved); err != nil {
		t.Fatalf("cleanup touched the moved copy outside the registered path: %v", err)
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("canceled copy transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
}

func TestSourceAnalysisInputPreparerAcceptsZeroByteSource(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	path := filepath.Join(fixture.sourcePath, "audio.bin")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fixture.work.SizeBytes, fixture.work.Mtime = 0, info.ModTime()
	fixture.location.SizeBytes, fixture.location.Mtime = 0, info.ModTime()
	fixture.artifacts.size, fixture.artifacts.mtime = 0, info.ModTime()
	input, err := fixture.preparer.Prepare(context.Background(), fixture.fence)
	if err != nil {
		t.Fatalf("Prepare zero-byte source: %v", err)
	}
	defer func() { _ = input.Close() }()
	if fixture.artifacts.readyCalls != 1 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("zero-byte transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if info, err := os.Stat(fixture.finalPath()); err != nil || info.Size() != 0 {
		t.Fatalf("zero-byte staged artifact: info=%v error=%v", info, err)
	}
}

func TestSourceAnalysisInputPreparerRetainsReadyFileWhenReadyCommitFails(t *testing.T) {
	commitErr := errors.New("ready transaction failed")
	fixture := newInputPreparerFixture(t, nil)
	fixture.artifacts.readyErr = commitErr
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); !errors.Is(err, commitErr) {
		t.Fatalf("Prepare error = %v, want commit error", err)
	}
	if fixture.artifacts.readyCalls != 1 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("commit failure transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); err != nil {
		t.Fatalf("completed artifact was not retained: %v", err)
	}
}

func TestSourceAnalysisInputPreparerDoesNotPublishWhenFenceChangesDuringCopy(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	fixture.preparer.outputOpen = wrappingOutputOpener{OutputOpener: sourcefs.NewOutputOpener(), wrap: func(file sourcefs.OutputFile) sourcefs.OutputFile {
		return &mutatingOutputFile{OutputFile: file, mutate: func() error { fixture.artifacts.fence.JobID++; return nil }}
	}}
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); err == nil {
		t.Fatal("Prepare accepted a stale fence")
	}
	if fixture.artifacts.readyCalls != 1 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("stale fence transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); err != nil {
		t.Fatalf("stale-fence artifact was not retained: %v", err)
	}
}

func TestSourceAnalysisInputPreparerForgetsRowButPreservesCollisionBytes(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	if err := os.MkdirAll(filepath.Dir(fixture.finalPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	const foreign = "foreign bytes"
	if err := os.WriteFile(fixture.finalPath(), []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); err == nil {
		t.Fatal("Prepare unexpectedly overwrote a colliding artifact")
	}
	if fixture.artifacts.forgetCalls != 1 || fixture.artifacts.readyCalls != 0 {
		t.Fatalf("collision transitions: forget=%d ready=%d", fixture.artifacts.forgetCalls, fixture.artifacts.readyCalls)
	}
	got, err := os.ReadFile(fixture.finalPath())
	if err != nil || string(got) != foreign {
		t.Fatalf("collision bytes changed: %q, error=%v", got, err)
	}
}

func TestSourceAnalysisInputPreparerCancellationDuringDirectorySetupPreservesSharedPath(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	staging := filepath.Join(fixture.workPath, "analysis", "staging")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(staging, "unrelated")
	if err := os.WriteFile(sibling, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.preparer.outputOpen = wrappingOutputOpener{OutputOpener: sourcefs.NewOutputOpener(), afterOpenDir: func(name string) error {
		if name == "staging" {
			cancel()
		}
		return nil
	}}
	if _, err := fixture.preparer.Prepare(ctx, fixture.fence); !errors.Is(err, context.Canceled) {
		t.Fatalf("Prepare error = %v, want context cancellation", err)
	}
	if got, err := os.ReadFile(sibling); err != nil || string(got) != "unrelated" {
		t.Fatalf("shared directory or sibling changed: %q, error=%v", got, err)
	}
	if _, err := os.Stat(fixture.finalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory setup created a leaf: %v", err)
	}
	if fixture.artifacts.forgetCalls != 1 || fixture.artifacts.readyCalls != 0 {
		t.Fatalf("directory setup transitions: forget=%d ready=%d", fixture.artifacts.forgetCalls, fixture.artifacts.readyCalls)
	}
}

func TestSourceAnalysisInputPreparerSettlesOnlyProvenCreationOutcome(t *testing.T) {
	tests := []struct {
		name        string
		outcome     sourcefs.CreationOutcome
		createErr   error
		hasLeaf     bool
		giveHandle  bool
		wantLeaf    bool
		wantForgets int
	}{
		{"definite noncreation", sourcefs.CreationNotCreated, os.ErrPermission, false, false, false, 1},
		{"ambiguous collision", sourcefs.CreationUnknown, os.ErrExist, true, true, true, 0},
		{"proven creation without handle", sourcefs.CreationCreated, os.ErrPermission, true, false, true, 0},
		{"cancelled after exclusive create", sourcefs.CreationCreated, context.Canceled, true, true, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newInputPreparerFixture(t, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sibling := filepath.Join(filepath.Dir(fixture.finalPath()), "other")
			if err := os.MkdirAll(filepath.Dir(sibling), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sibling, []byte("unrelated"), 0o600); err != nil {
				t.Fatal(err)
			}
			var tracked *closingAnalysisOutputFile
			fixture.preparer.createOutput = func(ctx context.Context, parent sourcefs.OutputDirectory, name string) (sourcefs.OutputFile, sourcefs.CreationOutcome, error) {
				if !tt.hasLeaf {
					return nil, tt.outcome, tt.createErr
				}
				file, outcome, err := sourcefs.CreateOwnedRegular(ctx, parent, name)
				if err != nil || outcome != sourcefs.CreationCreated {
					t.Fatalf("create fixture leaf: outcome=%v error=%v", outcome, err)
				}
				if !tt.giveHandle {
					if err := file.Close(); err != nil {
						t.Fatal(err)
					}
					return nil, tt.outcome, tt.createErr
				}
				if errors.Is(tt.createErr, context.Canceled) {
					cancel()
				}
				tracked = &closingAnalysisOutputFile{OutputFile: file}
				return tracked, tt.outcome, tt.createErr
			}
			if _, err := fixture.preparer.Prepare(ctx, fixture.fence); !errors.Is(err, tt.createErr) {
				t.Fatalf("Prepare error = %v, want %v", err, tt.createErr)
			}
			_, err := os.Stat(fixture.finalPath())
			if (tt.wantLeaf && err != nil) || (!tt.wantLeaf && !errors.Is(err, os.ErrNotExist)) {
				t.Fatalf("leaf stat = %v, want present: %v", err, tt.wantLeaf)
			}
			if got, err := os.ReadFile(sibling); err != nil || string(got) != "unrelated" {
				t.Fatalf("shared directory or sibling changed: %q, error=%v", got, err)
			}
			if tt.giveHandle && tracked.closes != 1 {
				t.Fatalf("created handle closed %d times, want 1", tracked.closes)
			}
			if fixture.artifacts.forgetCalls != tt.wantForgets || fixture.artifacts.readyCalls != 0 {
				t.Fatalf("creation transitions: forget=%d ready=%d", fixture.artifacts.forgetCalls, fixture.artifacts.readyCalls)
			}
		})
	}
}

func TestSourceAnalysisInputPreparerForgetFailurePreservesPrimaryAndCollision(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	fixture.artifacts.forgetErr = context.DeadlineExceeded
	path := fixture.finalPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := fixture.preparer.Prepare(t.Context(), fixture.fence)
	if !errors.Is(err, os.ErrExist) || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "forget uncreated source analysis artifact") {
		t.Fatalf("Prepare error = %v, want primary collision with secondary settlement diagnostic", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "foreign" {
		t.Fatalf("collision bytes changed: %q, error=%v", got, err)
	}
	if fixture.artifacts.forgetCalls != 1 || fixture.artifacts.readyCalls != 0 {
		t.Fatalf("settlement transitions: forget=%d ready=%d", fixture.artifacts.forgetCalls, fixture.artifacts.readyCalls)
	}
}

func TestSourceAnalysisInputPreparerRejectsMismatchedSourceBeforeAcquiring(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(fixture.sourcePath, "audio.bin"), future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); !errors.Is(err, ErrSourceAnalysisInputChanged) {
		t.Fatalf("Prepare error = %v, want confirmed input change", err)
	}
	// The retained source is validated before any artifact is acquired, so a
	// mismatch fails safely without creating an orphaned copy or ownership row.
	if fixture.artifacts.acquireCalls != 0 || fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("mismatch transitions: acquire=%d ready=%d forget=%d", fixture.artifacts.acquireCalls, fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); !os.IsNotExist(err) {
		t.Fatalf("mismatched source created an artifact at path: %v", err)
	}
}

func TestSourceAnalysisInputPreparerRemovesArtifactWhenSourceChangesDuringCopy(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	fixture.preparer.outputOpen = wrappingOutputOpener{OutputOpener: sourcefs.NewOutputOpener(), wrap: func(file sourcefs.OutputFile) sourcefs.OutputFile {
		return &mutatingOutputFile{OutputFile: file, mutate: func() error {
			path := filepath.Join(fixture.sourcePath, "audio.bin")
			if err := os.WriteFile(path, []byte(fixture.contents), 0o600); err != nil {
				return err
			}
			future := time.Now().Add(2 * time.Second)
			return os.Chtimes(path, future, future)
		}}
	}}
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); !errors.Is(err, ErrSourceAnalysisInputChanged) {
		t.Fatalf("Prepare error = %v, want confirmed input change", err)
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("post-copy mismatch transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("changed-source artifact was not removed: %v", err)
	}
}

func TestSourceAnalysisInputPreparerRemovesExclusivelyCreatedFileOnEarlyFailure(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	fixture.preparer.sourceOpen = deniedSourceAnalysisOpener{Opener: sourcefs.NewOpener(), source: fixture.sourcePath}
	if _, err := fixture.preparer.Prepare(t.Context(), fixture.fence); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Prepare = %v, want the source open error", err)
	}
	if _, err := os.Lstat(fixture.finalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exclusively created empty file was not removed: %v", err)
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("failed acquisition transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
}

type deniedSourceAnalysisOpener struct {
	sourcefs.Opener
	source string
}

func (opener deniedSourceAnalysisOpener) OpenRoot(ctx context.Context, path string) (sourcefs.Directory, error) {
	if path == opener.source {
		return nil, os.ErrPermission
	}
	return opener.Opener.OpenRoot(ctx, path)
}

func TestSourceAnalysisInputPreparerRejectsReplacedSourceNamespace(t *testing.T) {
	for _, replaceParent := range []bool{false, true} {
		name := "leaf"
		if replaceParent {
			name = "parent"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newInputPreparerFixture(t, nil)
			originalRelative := "audio.bin"
			if replaceParent {
				originalRelative = filepath.Join("nested", "audio.bin")
				if err := os.Mkdir(filepath.Join(fixture.sourcePath, "nested"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(fixture.sourcePath, "audio.bin"), filepath.Join(fixture.sourcePath, originalRelative)); err != nil {
					t.Fatal(err)
				}
				fixture.work.RelativePath = originalRelative
				fixture.location.RelativePath = originalRelative
			}
			originalPath := filepath.Join(fixture.sourcePath, originalRelative)
			info, err := os.Stat(originalPath)
			if err != nil {
				t.Fatal(err)
			}
			fixture.work.SizeBytes = info.Size()
			fixture.work.Mtime = info.ModTime()
			fixture.location.SizeBytes = info.Size()
			fixture.location.Mtime = info.ModTime()
			fixture.artifacts.size = info.Size()
			fixture.artifacts.mtime = info.ModTime()
			fixture.preparer.outputOpen = wrappingOutputOpener{OutputOpener: sourcefs.NewOutputOpener(), wrap: func(file sourcefs.OutputFile) sourcefs.OutputFile {
				return &mutatingOutputFile{OutputFile: file, mutate: func() error {
					if replaceParent {
						parent := filepath.Dir(originalPath)
						moved := parent + "-original"
						// Windows blocks a directory rename with an open descendant.
						// Park the borrowed file outside it, then restore the old tree.
						parked := filepath.Join(fixture.sourcePath, "audio.bin")
						if runtime.GOOS == "windows" {
							if err := os.Rename(originalPath, parked); err != nil {
								return err
							}
						}
						if err := os.Rename(parent, moved); err != nil {
							return err
						}
						if runtime.GOOS == "windows" {
							if err := os.Rename(parked, filepath.Join(moved, "audio.bin")); err != nil {
								return err
							}
						}
						if err := os.Mkdir(parent, 0o700); err != nil {
							return err
						}
					} else if err := os.Rename(originalPath, originalPath+"-original"); err != nil {
						return err
					}
					if err := os.WriteFile(originalPath, []byte(fixture.contents), 0o600); err != nil {
						return err
					}
					changed := info.ModTime().Add(2 * time.Second)
					return os.Chtimes(originalPath, changed, changed)
				}}
			}}
			if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); !errors.Is(err, ErrSourceAnalysisInputChanged) {
				t.Fatalf("Prepare = %v, want confirmed source version change", err)
			}
			if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
				t.Fatalf("replaced source transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
			}
		})
	}
}

func TestSourceAnalysisInputPreparerRejectsReplacedOutputDescendant(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	parentPath := filepath.Join(fixture.workPath, "analysis", "staging", fixture.work.SourceRootID.String())
	backupPath := parentPath + "-original"
	mutationCalls := 0
	var mutationErr error
	fixture.preparer.outputOpen = wrappingOutputOpener{
		OutputOpener: sourcefs.NewOutputOpener(),
		afterOpenDir: func(name string) error {
			if name != fixture.work.SourceRootID.String() || mutationCalls != 0 {
				return nil
			}
			mutationCalls++
			if err := os.Rename(parentPath, backupPath); err != nil {
				mutationErr = fmt.Errorf("rename output root directory: %w", err)
				return mutationErr
			}
			if err := os.Mkdir(parentPath, 0o700); err != nil {
				mutationErr = fmt.Errorf("recreate output root directory: %w", err)
				return mutationErr
			}
			return nil
		},
	}

	_, prepareErr := fixture.preparer.Prepare(context.Background(), fixture.fence)
	if mutationErr != nil {
		t.Fatalf("replace opened output root directory: %v", mutationErr)
	}
	if prepareErr == nil {
		t.Fatal("Prepare accepted a replaced output descendant")
	}
	if mutationCalls != 1 {
		t.Fatalf("ancestor mutation calls = %d, want 1", mutationCalls)
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("replaced output transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("configured namespace unexpectedly contains artifact: %v", err)
	}
	backupArtifactPath := filepath.Join(backupPath, fixture.work.ID.String(), filepath.Base(fixture.finalPath()))
	got, err := os.ReadFile(backupArtifactPath)
	if err != nil {
		t.Fatalf("read artifact through pinned ancestor backup: %v", err)
	}
	if string(got) != fixture.contents {
		t.Fatalf("pinned ancestor artifact content differs: got %d bytes, want %d", len(got), len(fixture.contents))
	}
}

func TestSourceAnalysisInputPreparerBoundsCopyWhenSourceGrows(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	var output *mutatingOutputFile
	fixture.preparer.outputOpen = wrappingOutputOpener{OutputOpener: sourcefs.NewOutputOpener(), wrap: func(file sourcefs.OutputFile) sourcefs.OutputFile {
		output = &mutatingOutputFile{OutputFile: file, mutate: func() error {
			input, err := os.OpenFile(filepath.Join(fixture.sourcePath, "audio.bin"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			if _, err := input.Write([]byte("growth")); err != nil {
				_ = input.Close()
				return err
			}
			return input.Close()
		}}
		return output
	}}
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); err == nil {
		t.Fatal("Prepare accepted a source that grew during copy")
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("growing source transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if output == nil || output.written != fixture.work.SizeBytes {
		t.Fatalf("expected a bounded copy of %d bytes, got %+v", fixture.work.SizeBytes, output)
	}
	if _, err := os.Stat(fixture.finalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed artifact was not removed: %v", err)
	}
}

func TestSourceAnalysisInputPreparerRejectsChangedOutputSymlinkNamespace(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	linkPath := filepath.Join(fixture.temp, "output-link")
	if err := os.Symlink(fixture.workPath, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	fixture.settings.changeOnSecondRead = linkPath
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); err == nil {
		t.Fatal("Prepare accepted a changed output namespace")
	}
	if fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("changed namespace transitions: ready=%d forget=%d", fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); err != nil {
		t.Fatalf("failed artifact should remain registered on disk: %v", err)
	}
}

func TestSourceAnalysisInputPreparerRejectsSourceSymlink(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	linked := filepath.Join(fixture.sourcePath, "linked.bin")
	if err := os.Symlink(filepath.Join(fixture.sourcePath, "audio.bin"), linked); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	fixture.work.RelativePath = "linked.bin"
	fixture.location.RelativePath = "linked.bin"
	if _, err := fixture.preparer.Prepare(context.Background(), fixture.fence); err == nil {
		t.Fatal("Prepare accepted a symlinked source file")
	}
	// The retained source is validated before any artifact is acquired, so the
	// symlink is rejected without creating an orphaned copy or ownership row.
	if fixture.artifacts.acquireCalls != 0 || fixture.artifacts.readyCalls != 0 || fixture.artifacts.forgetCalls != 0 {
		t.Fatalf("symlink transitions: acquire=%d ready=%d forget=%d", fixture.artifacts.acquireCalls, fixture.artifacts.readyCalls, fixture.artifacts.forgetCalls)
	}
	if _, err := os.Stat(fixture.finalPath()); !os.IsNotExist(err) {
		t.Fatalf("symlink failure created an artifact at path: %v", err)
	}
}

type inputPreparerFixture struct {
	t          *testing.T
	temp       string
	sourcePath string
	outputPath string
	workPath   string
	contents   string
	work       *persistence.SourceAnalysisWork
	location   *persistence.SourceLocation
	fence      persistence.SourceAnalysisArtifactFence
	artifactID uuid.UUID
	preparer   *SourceAnalysisInputPreparer
	artifacts  *inputArtifactRepository
	settings   *inputOutputSettings
	source     *countBorrowOpener
}

func newInputPreparerFixture(t *testing.T, wrap func(sourcefs.OutputFile) sourcefs.OutputFile) *inputPreparerFixture {
	t.Helper()
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sourcePath, outputPath, workPath := filepath.Join(temp, "source"), filepath.Join(temp, "output"), filepath.Join(temp, "work")
	if err := os.MkdirAll(sourcePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outputPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workPath, 0o700); err != nil {
		t.Fatal(err)
	}
	contents := strings.Repeat("sample-audio-data", 20_000)
	if err := os.WriteFile(filepath.Join(sourcePath, "audio.bin"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(sourcePath, "audio.bin"))
	if err != nil {
		t.Fatal(err)
	}
	rootID, workID, locationID := uuid.New(), uuid.New(), uuid.New()
	inventoryPath := sourcePath
	work := &persistence.SourceAnalysisWork{ID: workID, LocationID: locationID, CurrentLocationID: &locationID, SourceRootID: rootID, ConfiguredPath: sourcePath,
		InventoryPath: sourcePath, RelativePath: "audio.bin", SizeBytes: info.Size(), Mtime: info.ModTime()}
	location := &persistence.SourceLocation{SourceFile: domain.SourceFile{ID: locationID, SourceRootID: rootID, RelativePath: work.RelativePath, SizeBytes: info.Size(), Mtime: info.ModTime()}}
	root := &persistence.SourceRoot{ID: rootID, ConfiguredPath: sourcePath, InventoryPath: &inventoryPath, ProcessingMode: "staged"}
	fence := persistence.SourceAnalysisArtifactFence{WorkID: workID, OperationID: uuid.New(), OperationAttempt: 1, JobID: 71}
	artifactID := uuid.New()
	repository := &inputPreparerRepository{work: work, location: location, root: root}
	artifacts := &inputArtifactRepository{rootID: rootID, workID: workID, artifactID: artifactID, fence: fence, workDirectory: workPath, size: info.Size(), mtime: info.ModTime()}
	settings := &inputOutputSettings{path: workPath}
	counted := &countBorrowOpener{Opener: sourcefs.NewOpener(), sourcePath: sourcePath}
	outputOpener := sourcefs.NewOutputOpener()
	if wrap != nil {
		outputOpener = wrappingOutputOpener{OutputOpener: outputOpener, wrap: wrap}
	}
	preparer := NewSourceAnalysisInputPreparer(repository, artifacts, settings, counted, outputOpener)
	preparer.newID = func() uuid.UUID { return artifactID }
	return &inputPreparerFixture{t: t, temp: temp, sourcePath: sourcePath, outputPath: outputPath, workPath: workPath, contents: contents,
		work: work, location: location, fence: fence, artifactID: artifactID, preparer: preparer, artifacts: artifacts, settings: settings, source: counted}
}

func (fixture *inputPreparerFixture) finalPath() string {
	return filepath.Join(fixture.workPath, filepath.FromSlash(fixture.artifactPath(fixture.artifactID)))
}

func (fixture *inputPreparerFixture) artifactPath(id uuid.UUID) string {
	return sourcefs.StagedArtifactPath(fixture.work.SourceRootID, fixture.work.ID, id, fixture.work.RelativePath)
}

type inputPreparerRepository struct {
	work     *persistence.SourceAnalysisWork
	location *persistence.SourceLocation
	root     *persistence.SourceRoot
}

func (repository *inputPreparerRepository) GetNormalizedSourceAnalysisWork(context.Context, uuid.UUID) (*persistence.SourceAnalysisWork, *persistence.SourceLocation, error) {
	return repository.work, repository.location, nil
}
func (repository *inputPreparerRepository) GetSourceRoot(context.Context, uuid.UUID) (*persistence.SourceRoot, error) {
	return repository.root, nil
}

func (repository *inputPreparerRepository) GetSourceAnalysisInputSnapshot(context.Context, uuid.UUID) (*persistence.SourceAnalysisWork, *persistence.SourceLocation, *persistence.SourceRoot, error) {
	return repository.work, repository.location, repository.root, nil
}

type inputArtifactRepository struct {
	rootID          uuid.UUID
	workID          uuid.UUID
	artifactID      uuid.UUID
	fence           persistence.SourceAnalysisArtifactFence
	workDirectory   string
	size            int64
	mtime           time.Time
	readyCalls      int
	forgetCalls     int
	forgetErr       error
	readyErr        error
	acquireCalls    int
	bindCalls       int
	invalidateCalls int
	binding         *persistence.SourceAnalysisArtifact
}

func (repository *inputArtifactRepository) Acquire(_ context.Context, id uuid.UUID, fence persistence.SourceAnalysisArtifactFence, expectedWorkDirectory string) (*persistence.SourceAnalysisArtifact, error) {
	repository.acquireCalls++
	if id != repository.artifactID || fence != repository.fence || expectedWorkDirectory != repository.workDirectory {
		return nil, errors.New("unexpected acquire")
	}
	return &persistence.SourceAnalysisArtifact{ID: id, WorkID: repository.workID, RelativeOutputPath: sourcefs.StagedArtifactPath(repository.rootID, repository.workID, id, "audio.bin"),
		SourceSizeBytes: repository.size, SourceMtime: repository.mtime, OwnerOperationID: fence.OperationID, OwnerOperationAttempt: fence.OperationAttempt, OwnerJobID: fence.JobID,
		State: persistence.SourceAnalysisArtifactAcquiring}, nil
}

func (repository *inputArtifactRepository) GetBinding(context.Context, uuid.UUID) (*persistence.SourceAnalysisArtifact, error) {
	return repository.binding, nil
}
func (repository *inputArtifactRepository) ListRetained(context.Context, uuid.UUID) ([]*persistence.SourceAnalysisArtifact, error) {
	if repository.binding == nil {
		return nil, nil
	}
	return []*persistence.SourceAnalysisArtifact{repository.binding}, nil
}
func (repository *inputArtifactRepository) BindRetained(_ context.Context, id uuid.UUID, fence persistence.SourceAnalysisArtifactFence, expectedWorkDirectory string) (*persistence.SourceAnalysisArtifact, error) {
	repository.bindCalls++
	if repository.binding == nil || repository.binding.ID != id || fence != repository.fence || expectedWorkDirectory != repository.workDirectory {
		return nil, errors.New("unexpected retained bind")
	}
	return repository.binding, nil
}
func (repository *inputArtifactRepository) InvalidateBinding(_ context.Context, id uuid.UUID, fence persistence.SourceAnalysisArtifactFence) error {
	repository.invalidateCalls++
	if repository.binding == nil || repository.binding.ID != id || fence != repository.fence {
		return errors.New("unexpected retained invalidation")
	}
	return nil
}
func (repository *inputArtifactRepository) MarkReady(_ context.Context, id uuid.UUID, fence persistence.SourceAnalysisArtifactFence, staged fileversion.Stamp) (*persistence.SourceAnalysisArtifact, error) {
	repository.readyCalls++
	if repository.readyErr != nil {
		return nil, repository.readyErr
	}
	if fence != repository.fence {
		return nil, errors.New("stale delivery fence")
	}
	return &persistence.SourceAnalysisArtifact{ID: id, WorkID: repository.workID, State: persistence.SourceAnalysisArtifactReady,
		RelativeOutputPath: sourcefs.StagedArtifactPath(repository.rootID, repository.workID, id, "audio.bin"),
		SourceSizeBytes:    repository.size, SourceMtime: repository.mtime,
		StagedSizeBytes: &staged.SizeBytes, StagedMtime: &staged.MTime,
		OwnerOperationID: fence.OperationID, OwnerOperationAttempt: fence.OperationAttempt, OwnerJobID: fence.JobID}, nil
}

type syncFailingOutputFile struct {
	sourcefs.OutputFile
	err error
}

func (file *syncFailingOutputFile) Sync(context.Context) error { return file.err }
func (repository *inputArtifactRepository) ForgetUncreated(ctx context.Context, id uuid.UUID, fence persistence.SourceAnalysisArtifactFence) error {
	repository.forgetCalls++
	if id != repository.artifactID || fence != repository.fence {
		return errors.New("unexpected forget")
	}
	return errors.Join(ctx.Err(), repository.forgetErr)
}

type inputOutputSettings struct {
	path               string
	reads              int
	changeOnSecondRead string
}

func (settings *inputOutputSettings) GetOutputDirectory(context.Context) (string, bool, error) {
	settings.reads++
	if settings.reads >= 2 && settings.changeOnSecondRead != "" {
		return settings.changeOnSecondRead, true, nil
	}
	return settings.path, true, nil
}

func (settings *inputOutputSettings) GetWorkDirectory(ctx context.Context) (string, bool, error) {
	return settings.GetOutputDirectory(ctx)
}

type countBorrowOpener struct {
	sourcefs.Opener
	sourcePath     string
	borrowCount    int
	otherRootOpens int
}

func (opener *countBorrowOpener) OpenRoot(ctx context.Context, path string) (sourcefs.Directory, error) {
	if path != opener.sourcePath {
		opener.otherRootOpens++
	}
	directory, err := opener.Opener.OpenRoot(ctx, path)
	if err != nil {
		return nil, err
	}
	if path != opener.sourcePath {
		return directory, nil
	}
	return countBorrowDirectory{Directory: directory, opener: opener}, nil
}

type countBorrowDirectory struct {
	sourcefs.Directory
	opener *countBorrowOpener
}

func (directory countBorrowDirectory) OpenDir(ctx context.Context, name string) (sourcefs.Directory, error) {
	next, err := directory.Directory.OpenDir(ctx, name)
	if err != nil {
		return nil, err
	}
	return countBorrowDirectory{Directory: next, opener: directory.opener}, nil
}
func (directory countBorrowDirectory) OpenRegular(ctx context.Context, name string) (sourcefs.RegularFile, error) {
	file, err := directory.Directory.OpenRegular(ctx, name)
	if err != nil {
		return nil, err
	}
	return countBorrowFile{RegularFile: file, opener: directory.opener}, nil
}

type countBorrowFile struct {
	sourcefs.RegularFile
	opener *countBorrowOpener
}

func (file countBorrowFile) Borrow(ctx context.Context, callback func(*os.File) error) error {
	file.opener.borrowCount++
	return file.RegularFile.Borrow(ctx, callback)
}

type wrappingOutputOpener struct {
	sourcefs.OutputOpener
	wrap         func(sourcefs.OutputFile) sourcefs.OutputFile
	afterOpenDir func(string) error
}

func (opener wrappingOutputOpener) OpenRoot(ctx context.Context, path string) (sourcefs.OutputDirectory, error) {
	directory, err := opener.OutputOpener.OpenRoot(ctx, path)
	if err != nil {
		return nil, err
	}
	return wrappingOutputDirectory{OutputDirectory: directory, wrap: opener.wrap, afterOpenDir: opener.afterOpenDir}, nil
}

type wrappingOutputDirectory struct {
	sourcefs.OutputDirectory
	wrap         func(sourcefs.OutputFile) sourcefs.OutputFile
	afterOpenDir func(string) error
}

func (directory wrappingOutputDirectory) OpenOrCreateDir(ctx context.Context, name string) (sourcefs.OutputDirectory, error) {
	next, err := directory.OutputDirectory.OpenOrCreateDir(ctx, name)
	if err != nil {
		return nil, err
	}
	if directory.afterOpenDir != nil {
		if err := directory.afterOpenDir(name); err != nil {
			_ = next.Close()
			return nil, err
		}
	}
	return wrappingOutputDirectory{OutputDirectory: next, wrap: directory.wrap, afterOpenDir: directory.afterOpenDir}, nil
}
func (directory wrappingOutputDirectory) CreateExclusive(ctx context.Context, name string) (sourcefs.OutputFile, error) {
	file, err := directory.OutputDirectory.CreateExclusive(ctx, name)
	if err != nil {
		return nil, err
	}
	if directory.wrap != nil {
		file = directory.wrap(file)
	}
	return file, nil
}

type failingOutputFile struct {
	sourcefs.OutputFile
	after   int64
	written int64
	err     error
}

type mutatingOutputFile struct {
	sourcefs.OutputFile
	mutate  func() error
	done    bool
	written int64
}

func (file *mutatingOutputFile) Write(ctx context.Context, content []byte) (int, error) {
	if !file.done {
		file.done = true
		if err := file.mutate(); err != nil {
			return 0, err
		}
	}
	n, err := file.OutputFile.Write(ctx, content)
	file.written += int64(n)
	return n, err
}

type closingAnalysisOutputFile struct {
	sourcefs.OutputFile
	closes int
}

func (file *closingAnalysisOutputFile) Close() error {
	file.closes++
	return file.OutputFile.Close()
}

func (file *failingOutputFile) Write(ctx context.Context, content []byte) (int, error) {
	remaining := file.after - file.written
	if remaining <= 0 {
		return 0, file.err
	}
	if int64(len(content)) > remaining {
		content = content[:remaining]
	}
	written, err := file.OutputFile.Write(ctx, content)
	file.written += int64(written)
	if err != nil {
		return written, err
	}
	if file.written >= file.after {
		return written, file.err
	}
	return written, nil
}
