package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestEnumerateSourceTreeRejectsReplacedRootNamespace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not allow renaming a source root while enumeration holds its directory handle")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeSourceScanFile(t, root, "album/track.flac", "original")
	replacement := t.TempDir()
	writeSourceScanFile(t, replacement, "album/track.flac", "replacement")
	moved := root + "-pinned"
	t.Cleanup(func() {
		_ = os.RemoveAll(moved)
	})
	var replaced bool
	_, err = enumerateSourceTree(context.Background(), sourcefs.NewOpener(), root, nil, func(SourceWalkEntry) error {
		if replaced {
			return nil
		}
		if err := os.Rename(root, moved); err != nil {
			return err
		}
		if err := os.Rename(replacement, root); err != nil {
			return err
		}
		replaced = true
		return nil
	})
	if err == nil {
		t.Fatal("enumeration succeeded after the pathname root was replaced")
	}
	if !replaced {
		t.Fatal("enumeration did not visit the source file")
	}
}

func TestSourceScanRejectsMissingInventoryPathThatExistsInFreshNamespace(t *testing.T) {
	repository, scan, request := newSourceScanFixture(t)
	name := "present.flac"
	writeSourceScanFile(t, repository.root.ConfiguredPath, name, "audio")
	repository.identityTargets = []persistence.SourceScanIdentityTarget{{RelativePath: name}}
	staleRoot := &sourceWalkFakeDirectory{}
	scan.opener = &sourceScanStaleRootOpener{Opener: sourcefs.NewOpener(), staleRoot: staleRoot}
	_, err := scan.EnumerateObserved(t.Context(), request, nil)
	if facts := deliverydiagnostic.FactsOf(err); err == nil || facts.Reason != "inputs_changed" {
		t.Fatalf("scan = %v (%+v), want a namespace change", err, facts)
	}
	if len(repository.candidates[request.OperationID]) != 0 {
		t.Fatal("stale enumeration persisted candidates")
	}
}

func TestSourceScanAcceptsDeletedPathWhenOnlyDifferentSpellingExists(t *testing.T) {
	repository, scan, request := newSourceScanFixture(t)
	writeSourceScanFile(t, repository.root.ConfiguredPath, "Present.flac", "audio")
	repository.identityTargets = []persistence.SourceScanIdentityTarget{{RelativePath: "present.flac"}}
	_, err := scan.EnumerateObserved(t.Context(), request, nil)
	if err != nil {
		t.Fatal(err)
	}
	if candidates := repository.candidates[request.OperationID]; len(candidates) != 1 || candidates[0].RelativePath != "Present.flac" {
		t.Fatalf("scan candidates = %+v, want the listed spelling", candidates)
	}
}

type sourceScanStaleRootOpener struct {
	sourcefs.Opener
	staleRoot sourcefs.Directory
}

func (opener *sourceScanStaleRootOpener) OpenRoot(ctx context.Context, path string) (sourcefs.Directory, error) {
	if opener.staleRoot != nil {
		root := opener.staleRoot
		opener.staleRoot = nil
		return root, nil
	}
	return opener.Opener.OpenRoot(ctx, path)
}

func TestSourceAnalysisInPlaceAcceptsReplacementWithSameObservedVersion(t *testing.T) {
	fixture := newInputPreparerFixture(t, nil)
	input, err := fixture.preparer.PrepareMode(t.Context(), fixture.fence, "in_place")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	path := filepath.Join(fixture.sourcePath, fixture.work.RelativePath)
	if err := os.Rename(path, path+".held"); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) {
			t.Skipf("cannot rename a pinned Windows input: %v", err)
		}
		t.Fatal(err)
	}
	replacement := []byte(fixture.contents)
	replacement[0] ^= 0xff
	if err := os.WriteFile(path, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fixture.work.Mtime, fixture.work.Mtime); err != nil {
		t.Fatal(err)
	}
	if err := input.Validate(t.Context()); err != nil {
		t.Fatalf("same-version replacement was rejected: %v", err)
	}
}
