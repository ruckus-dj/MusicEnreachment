package service

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
)

const simpleStagingTestTarget = "album/track.flac"

// This baseline captures the pre-return ownership gap; update it when staging
// creation owns and safely removes its partial directory on failure.
func TestSimplePublicationStagingWriterCreationFailureBaseline(t *testing.T) {
	t.Parallel()
	output, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := openSimpleStagingTestRoot(t, output)
	primary := &os.PathError{Op: "open", Path: "private-staging-path", Err: fs.ErrPermission}
	closing := errors.New("injected staging close failure")
	wrapped := &failingSimpleStagingRoot{OutputDirectory: root, primary: primary, closing: closing}
	work, err := createSimplePublicationStaging(t.Context(), wrapped, output, "track.flac")
	if work != nil || !errors.Is(err, primary) || !errors.Is(err, closing) {
		t.Fatalf("work=%v error=%v; want both creation and close failures", work, err)
	}
	mainErr, cleanupErr := deliverydiagnostic.SplitCleanup(err)
	if facts := deliverydiagnostic.FactsOf(mainErr); facts.Action != deliverydiagnostic.ActionCreateWriterMarker ||
		facts.Role != deliverydiagnostic.RoleWriterMarker || facts.Reason != deliverydiagnostic.ReasonPermissionDenied ||
		facts.NextStep != deliverydiagnostic.NextCheckPermissions {
		t.Fatalf("primary diagnostic = %+v", facts)
	}
	if facts := deliverydiagnostic.FactsOf(cleanupErr); facts.Action != deliverydiagnostic.ActionCloseStaging || facts.Stage != deliverydiagnostic.StageCleaningUp {
		t.Fatalf("cleanup diagnostic = %+v", facts)
	}
	entries, err := os.ReadDir(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !entries[0].IsDir() || entries[0].Name() != wrapped.createdName {
		t.Fatalf("unexpected remaining staging entries: %v", entries)
	}
	children, err := os.ReadDir(filepath.Join(output, wrapped.createdName))
	if err != nil || len(children) != 0 {
		t.Fatalf("expected empty abandoned staging directory; entries=%v error=%v", children, err)
	}
}

// Simulates the witness error after the marker was created. It does not
// simulate the Linux statx syscall or establish why that error was returned.
func TestSimplePublicationStagingWitnessFailureBaseline(t *testing.T) {
	t.Parallel()
	output, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := openSimpleStagingTestRoot(t, output)
	wrapped := &failingSimpleStagingRoot{OutputDirectory: root, witnessFailure: true}
	work, err := createSimplePublicationStaging(t.Context(), wrapped, output, "track.flac")
	if work != nil || !errors.Is(err, sourcefs.ErrStagedWitnessUnavailable) {
		t.Fatalf("work=%v error=%v; want witness failure", work, err)
	}
	if facts := deliverydiagnostic.FactsOf(err); facts.Reason != deliverydiagnostic.ReasonFileWitnessUnavailable ||
		facts.Action != deliverydiagnostic.ActionInitializeWriterMarker {
		t.Fatalf("writer witness diagnostic = %+v", facts)
	}
	entries, err := os.ReadDir(filepath.Join(output, wrapped.createdName))
	if err != nil || len(entries) != 1 || entries[0].Name() != publicationStagingWriterLock {
		t.Fatalf("expected abandoned writer marker; entries=%v error=%v", entries, err)
	}
}

type failingSimpleStagingRoot struct {
	sourcefs.OutputDirectory
	primary, closing error
	createdName      string
	witnessFailure   bool
}

func (root *failingSimpleStagingRoot) CreateDirExclusiveWithMode(ctx context.Context, name string, mode fs.FileMode) (sourcefs.OutputDirectory, error) {
	dir, err := root.OutputDirectory.(sourcefs.OutputDirectoryModeCreator).CreateDirExclusiveWithMode(ctx, name, mode)
	if err != nil {
		return nil, err
	}
	root.createdName = name
	return &failingSimpleStagingDir{OutputDirectory: dir, primary: root.primary, closing: root.closing, witnessFailure: root.witnessFailure}, nil
}

type failingSimpleStagingDir struct {
	sourcefs.OutputDirectory
	primary, closing error
	witnessFailure   bool
}

func (dir *failingSimpleStagingDir) CreateExclusive(ctx context.Context, name string) (sourcefs.OutputFile, error) {
	if !dir.witnessFailure {
		return nil, dir.primary
	}
	file, err := dir.OutputDirectory.CreateExclusive(ctx, name)
	if err != nil {
		return nil, err
	}
	return failingSimpleStagingFile{OutputFile: file}, nil
}

func (dir *failingSimpleStagingDir) Close() error {
	return errors.Join(dir.OutputDirectory.Close(), dir.closing)
}

type failingSimpleStagingFile struct{ sourcefs.OutputFile }

func (failingSimpleStagingFile) BorrowRead(context.Context, func(*os.File) error) error {
	return sourcefs.ErrStagedWitnessUnavailable
}

func TestSimplePublicationStagingCrossProcessLease(t *testing.T) {
	if child := os.Getenv("MELOTROVE_TEST_ORDINARY_STAGING"); child != "" {
		var locator simplePublicationStagingLocator
		if err := json.Unmarshal([]byte(os.Getenv("MELOTROVE_TEST_ORDINARY_LOCATOR")), &locator); err != nil {
			t.Fatal(err)
		}
		root := openSimpleStagingTestRoot(t, child)
		contender, err := openSimplePublicationStaging(t.Context(), root, child, simpleStagingTestTarget, locator)
		if !errors.Is(err, errSimplePublicationStagingBusy) || contender != nil {
			t.Fatalf("cross-process contender: work=%v, error=%v", contender, err)
		}
		return
	}
	t.Parallel()
	output, root, work := makeSimpleStagingTestWork(t)
	ctx := t.Context()
	if err := work.withLease(ctx, func(ctx context.Context) error {
		if tools.PublicationStagingLeaseFromContext(ctx) == nil {
			t.Fatal("publication command did not receive the lease descriptor")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(work.locator)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSimplePublicationStagingCrossProcessLease$")
	cmd.Env = append(os.Environ(), "MELOTROVE_TEST_ORDINARY_STAGING="+output, "MELOTROVE_TEST_ORDINARY_LOCATOR="+string(raw))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cross-process lease check: %v: %s", err, out)
	}
	if err := work.close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openSimplePublicationStaging(ctx, root, output, simpleStagingTestTarget, work.locator)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.close(); err != nil {
			t.Error(err)
		}
	})
	if err := reopened.cleanup(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(work.absolute); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("settled staging remains: %v", err)
	}
}

func TestSimplePublicationStagingNeverCreatesRecoveryLease(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing lease", "replacement lease", "symlink lease", "redirected staging", "redirected output parent"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			output, root, work := makeSimpleStagingTestWork(t)
			ctx := t.Context()
			if err := work.close(); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(work.absolute, publicationStagingWriterLock)
			switch mode {
			case "missing lease", "replacement lease", "symlink lease":
				// Rename the old inode rather than unlinking it to ensure a
				// fresh inode even on filesystems that recycle IDs fast.
				old := filepath.Join(output, "old-writer")
				if err := os.Rename(marker, old); err != nil {
					t.Fatal(err)
				}
				if mode == "replacement lease" {
					if err := os.WriteFile(marker, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "symlink lease" {
					simpleStagingTestSymlink(t, old, marker)
				}
			case "redirected staging", "redirected output parent":
				redirect := work.absolute
				if mode == "redirected output parent" {
					redirect = filepath.Dir(redirect)
				}
				moved := redirect + "-moved"
				if err := os.Rename(redirect, moved); err != nil {
					t.Fatal(err)
				}
				simpleStagingTestSymlink(t, moved, redirect)
			}
			if reopened, err := openSimplePublicationStaging(ctx, root, output, simpleStagingTestTarget, work.locator); reopened != nil || err == nil {
				t.Fatalf("recovery accepted %s: work=%v, error=%v", mode, reopened, err)
			}
			if mode == "missing lease" {
				if _, err := os.Lstat(marker); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("recovery created a marker: %v", err)
				}
			}
		})
	}
}

func TestSimplePublicationStagingPrunesScratchAndOnlyCleansExactCandidate(t *testing.T) {
	t.Parallel()
	output, root, work := makeSimpleStagingTestWork(t)
	ctx := t.Context()
	name := filepath.Base(simpleStagingTestTarget)
	candidate := filepath.Join(work.absolute, name)
	scratch := filepath.Join(work.absolute, ".current-inspection-test")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, name), []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("candidate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := work.prunePreparation(ctx, name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(scratch); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("scratch remained after pruning: %v", err)
	}
	info, digest, witness, err := observeSimplePublicationCandidate(ctx, work.dir, name)
	if err != nil || digest == "" || !witness.Valid() {
		t.Fatalf("measure candidate: digest=%q witness=%v err=%v", digest, witness, err)
	}
	if err := work.syncCandidate(ctx, name, info); err != nil {
		t.Fatal(err)
	}
	if err := work.close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openSimplePublicationStaging(ctx, root, output, simpleStagingTestTarget, work.locator)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.close(); err != nil {
			t.Error(err)
		}
	})
	foreign := filepath.Join(work.absolute, "foreign")
	if err := os.WriteFile(foreign, []byte("do not remove"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reopened.cleanup(ctx, name, info); err == nil {
		t.Fatal("cleanup accepted unrelated private directory contents")
	}
	if _, err := os.Lstat(candidate); err != nil {
		t.Fatalf("cleanup touched candidate in ambiguous directory: %v", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(output, "old-candidate")
	if err := os.Rename(candidate, old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("candidate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(candidate, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	_, copyDigest, copyWitness, err := observeSimplePublicationCandidate(ctx, reopened.dir, name)
	if err != nil || copyDigest != digest || copyWitness == witness {
		t.Fatalf("same bytes at a new inode: digest=%q witness=%v err=%v", copyDigest, copyWitness, err)
	}
	if err := reopened.cleanup(ctx, name, info); err == nil {
		t.Fatal("cleanup removed a different candidate with the same bytes and stamp")
	}
	if err := os.Remove(candidate); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(old, candidate); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(output, filepath.FromSlash(simpleStagingTestTarget))
	if err := reopened.parent.(sourcefs.OutputMutation).RenameNoReplace(ctx, reopened.dir, name, reopened.parent, name); err != nil {
		t.Fatal(err)
	}
	installedInfo, installedDigest, installedWitness, err := observeSimplePublicationCandidate(ctx, reopened.parent, name)
	if err != nil || !samePublicationCandidateMeasurement(info, installedInfo) || digest != installedDigest || witness != installedWitness {
		t.Fatalf("native move lost candidate identity: %v", err)
	}
	if err := reopened.cleanup(ctx, name, nil); err != nil {
		t.Fatal(err)
	}
	if bytes, err := os.ReadFile(installed); err != nil || string(bytes) != "candidate" {
		t.Fatalf("cleanup touched installed output: %q, %v", bytes, err)
	}
}

func openSimpleStagingTestRoot(t *testing.T, output string) sourcefs.OutputDirectory {
	t.Helper()
	root, err := sourcefs.NewOutputOpener().OpenRoot(t.Context(), output)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func makeSimpleStagingTestWork(t *testing.T) (string, sourcefs.OutputDirectory, *simplePublicationStaging) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("requires native same-volume publication staging")
	}
	output, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(output, "album"), 0o700); err != nil {
		t.Fatal(err)
	}
	root := openSimpleStagingTestRoot(t, output)
	work, err := createSimplePublicationStaging(t.Context(), root, output, simpleStagingTestTarget)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := work.close(); err != nil {
			t.Error(err)
		}
	})
	return output, root, work
}

func simpleStagingTestSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
}
