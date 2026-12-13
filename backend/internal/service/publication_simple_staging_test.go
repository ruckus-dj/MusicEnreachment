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

	"github.com/google/uuid"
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
	work, err := createSimplePublicationStaging(t.Context(), wrapped, output, "track.flac", simplePublicationStagingPrefix+uuid.NewString())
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

func TestSimplePublicationStagingCreatesVersionedLeaseMarker(t *testing.T) {
	t.Parallel()
	_, _, work := makeSimpleStagingTestWork(t)
	marker := filepath.Join(work.absolute, publicationStagingWriterLock)
	info, err := os.Stat(marker)
	if err != nil || !work.locator.LeaseVersion.Matches(info) {
		t.Fatalf("marker does not match registered version: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != work.locator.LeaseToken.String() {
		t.Fatalf("marker does not contain registered token: %v", err)
	}
}

type failingSimpleStagingRoot struct {
	sourcefs.OutputDirectory
	primary, closing error
	createdName      string
}

func (root *failingSimpleStagingRoot) CreateDirExclusiveWithMode(ctx context.Context, name string, mode fs.FileMode) (sourcefs.OutputDirectory, error) {
	dir, err := root.OutputDirectory.(sourcefs.OutputDirectoryModeCreator).CreateDirExclusiveWithMode(ctx, name, mode)
	if err != nil {
		return nil, err
	}
	root.createdName = name
	return &failingSimpleStagingDir{OutputDirectory: dir, primary: root.primary, closing: root.closing}, nil
}

type failingSimpleStagingDir struct {
	sourcefs.OutputDirectory
	primary, closing error
}

func (dir *failingSimpleStagingDir) CreateExclusive(ctx context.Context, name string) (sourcefs.OutputFile, error) {
	return nil, dir.primary
}

func (dir *failingSimpleStagingDir) Close() error {
	return errors.Join(dir.OutputDirectory.Close(), dir.closing)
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
				old := filepath.Join(output, "old-writer")
				if err := os.Rename(marker, old); err != nil {
					t.Fatal(err)
				}
				if mode == "replacement lease" {
					// Matching marker size and timestamp aren't a lease token.
					writeOrdinaryVersionTestFile(t, marker, "00000000-0000-0000-0000-000000000000", work.locator.LeaseVersion.MTime)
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
	scratch, err := work.createInspection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inspectionFile := filepath.Join(scratch, name)
	if err := os.WriteFile(inspectionFile, []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := work.rememberScratch(ctx, inspectionFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("candidate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := work.rememberScratch(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if err := work.prunePreparation(ctx, name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(scratch); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("scratch remained after pruning: %v", err)
	}
	info, digest, err := observeSimplePublicationCandidate(ctx, work.dir, name)
	if err != nil || digest == "" {
		t.Fatalf("measure candidate: digest=%q err=%v", digest, err)
	}
	proof := ordinaryFileMeasurement(simpleStagingTestTarget, info, digest).Identity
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
	if err := reopened.cleanup(ctx, name, nil); err == nil {
		t.Fatal("cleanup removed a known path without proof of its contents")
	}
	assertOrdinaryVersionTestBytes(t, candidate, "candidate")
	foreign := filepath.Join(work.absolute, "foreign")
	if err := os.WriteFile(foreign, []byte("do not remove"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reopened.cleanup(ctx, name, &proof); err == nil {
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
	writeOrdinaryVersionTestFile(t, candidate, "different", info.ModTime())
	changedInfo, changedDigest, err := observeSimplePublicationCandidate(ctx, reopened.dir, name)
	if err != nil || !matchesOrdinaryPublicationVersion(changedInfo, proof) || changedDigest == digest {
		t.Fatalf("fixture requires same version and different digest: %v", err)
	}
	if err := reopened.cleanup(ctx, name, &proof); err == nil {
		t.Fatal("cleanup removed unrelated bytes with the same file version")
	}
	assertOrdinaryVersionTestBytes(t, candidate, "different")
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
	installedInfo, installedDigest, err := observeSimplePublicationCandidate(ctx, reopened.parent, name)
	if err != nil || !ordinaryFileMatches(installedInfo, installedDigest, proof) {
		t.Fatalf("native move did not retain candidate proof: %v", err)
	}
	if err := reopened.cleanup(ctx, name, nil); err != nil {
		t.Fatal(err)
	}
	if bytes, err := os.ReadFile(installed); err != nil || string(bytes) != "candidate" {
		t.Fatalf("cleanup touched installed output: %q, %v", bytes, err)
	}
}

func TestSimplePublicationStagingPrunePreservesUnregisteredEntries(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{
		"unknown file", "unknown directory", "unknown file inside inspection",
		"replacement inspection directory", "changed registered file",
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			output, _, work := makeSimpleStagingTestWork(t)
			ctx := t.Context()
			filename := filepath.Join(work.absolute, "unexpected")
			switch mode {
			case "unknown directory":
				dir := filepath.Join(work.absolute, ".current-inspection-foreign")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				filename = filepath.Join(dir, "unexpected")
			case "unknown file inside inspection":
				dir, err := work.createInspection(ctx)
				if err != nil {
					t.Fatal(err)
				}
				filename = filepath.Join(dir, "unexpected")
			case "replacement inspection directory":
				dir, err := work.createInspection(ctx)
				if err != nil {
					t.Fatal(err)
				}
				filename = filepath.Join(dir, "unexpected")
				if err := os.WriteFile(filename, []byte("original"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := work.rememberScratch(ctx, filename); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(dir, filepath.Join(output, "previous-inspection")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			case "changed registered file":
				if err := os.WriteFile(filename, []byte("original"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := work.rememberScratch(ctx, filename); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filename, []byte("foreign content"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := work.prunePreparation(ctx, ""); err == nil {
				t.Fatal("pruning did not report unexpected scratch")
			}
			assertOrdinaryVersionTestBytes(t, filename, "foreign content")
		})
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
	work, err := createSimplePublicationStaging(t.Context(), root, output, simpleStagingTestTarget, simplePublicationStagingPrefix+uuid.NewString())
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
