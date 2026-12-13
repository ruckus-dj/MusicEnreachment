package settings

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type sourceOverlapFileInfo struct{ name string }

func (i sourceOverlapFileInfo) Name() string     { return i.name }
func (sourceOverlapFileInfo) Size() int64        { return 0 }
func (sourceOverlapFileInfo) Mode() os.FileMode  { return os.ModeDir | 0o755 }
func (sourceOverlapFileInfo) ModTime() time.Time { return time.Time{} }
func (sourceOverlapFileInfo) IsDir() bool        { return true }
func (sourceOverlapFileInfo) Sys() any           { return nil }
func (sourceOverlapFileInfo) Type() fs.FileMode  { return fs.ModeDir }
func (i sourceOverlapFileInfo) Info() (fs.FileInfo, error) {
	return i, nil
}

// entries maps successful lookup paths to their stored basename. Aliases are
// visible to Stat but are not independently returned by ReadDir.
func withSourceOverlapFilesystem(t *testing.T, entries map[string]string, statError map[string]error) *int {
	t.Helper()
	previous := sourcePathFilesystem
	creates := 0
	restoreCreateHook := SetFilesystemCreateAttemptHook(func(string) { creates++ })
	sourcePathFilesystem.stat = func(path string) (os.FileInfo, error) {
		if err := statError[path]; err != nil {
			return nil, err
		}
		name, ok := entries[path]
		if !ok {
			return nil, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
		}
		return sourceOverlapFileInfo{name: name}, nil
	}
	sourcePathFilesystem.evalSymlinks = func(path string) (string, error) {
		if err := statError[path]; err != nil {
			return "", err
		}
		if _, ok := entries[path]; ok {
			return path, nil
		}
		return "", &fs.PathError{Op: "lstat", Path: path, Err: fs.ErrNotExist}
	}
	sourcePathFilesystem.readDir = func(parent string) ([]os.DirEntry, error) {
		var result []os.DirEntry
		for path, name := range entries {
			if filepath.Dir(path) == parent && filepath.Base(path) == name {
				result = append(result, sourceOverlapFileInfo{name: name})
			}
		}
		return result, nil
	}
	t.Cleanup(func() {
		restoreCreateHook()
		sourcePathFilesystem = previous
	})
	return &creates
}

func sourceOverlapRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(root)
}

func TestSourcePathsOverlapMixedCaseAliasesContinueComponentComparison(t *testing.T) {
	root := sourceOverlapRoot(t)
	source := filepath.Join(root, "Music", "Album")
	managed := filepath.Join(root, "music", "album", "output")
	withSourceOverlapFilesystem(t, map[string]string{
		root: "root", filepath.Join(root, "Music"): "Music", filepath.Join(root, "music"): "Music",
		filepath.Join(root, "Music", "Album"): "Album", filepath.Join(root, "Music", "album"): "album",
		filepath.Join(root, "music", "album"): "album",
	}, nil)
	got, err := SourcePathsOverlap(source, managed)
	if err != nil || got {
		t.Fatalf("mixed case aliases overlap = %t, %v; want distinct", got, err)
	}
}

func TestSourcePathsOverlapExistingUnicodeAliases(t *testing.T) {
	root := sourceOverlapRoot(t)
	nfc := filepath.Join(root, "caf\u00e9")
	nfd := filepath.Join(root, "cafe\u0301")
	withSourceOverlapFilesystem(t, map[string]string{root: "root", nfc: filepath.Base(nfc), nfd: filepath.Base(nfc)}, nil)
	got, err := SourcePathsOverlap(nfc, filepath.Join(nfd, "prospective"))
	if err != nil || !got {
		t.Fatalf("existing Unicode aliases overlap = %t, %v; want true", got, err)
	}
}

func TestSourcePathsOverlapProspectiveUnicodeAmbiguityFailsClosed(t *testing.T) {
	root := sourceOverlapRoot(t)
	source := filepath.Join(root, "caf\u00e9")
	managed := filepath.Join(root, "cafe\u0301", "prospective")
	withSourceOverlapFilesystem(t, map[string]string{root: "root", filepath.Join(root, "caf\u00e9"): "nfc"}, nil)
	got, err := SourcePathsOverlap(source, managed)
	if err == nil || got {
		t.Fatalf("prospective Unicode ambiguity = %t, %v; want an error", got, err)
	}
}

func TestSourcePathsOverlapCaseSensitiveMissingSiblingIsDistinctBothDirections(t *testing.T) {
	root := sourceOverlapRoot(t)
	upper := filepath.Join(root, "Music")
	lower := filepath.Join(root, "music")
	missing := filepath.Join(lower, "absent", "output")
	entries := map[string]string{root: "root", upper: "Music"}
	t.Run("prospective managed spelling", func(t *testing.T) {
		withSourceOverlapFilesystem(t, entries, nil)
		got, err := SourcePathsOverlap(upper, missing)
		if err != nil || got {
			t.Fatalf("case-sensitive missing managed sibling overlap = %t, %v; want distinct", got, err)
		}
	})
	for _, test := range []struct {
		name   string
		first  string
		second string
	}{
		{
			name: "existing spelling first", first: upper, second: missing,
		},
		{
			name: "existing spelling second", first: missing, second: upper,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			withSourceOverlapFilesystem(t, entries, nil)
			got, err := comparePathComponents(test.first, test.second, false)
			if err != nil || got {
				t.Fatalf("case-sensitive missing sibling overlap = %t, %v; want distinct", got, err)
			}
		})
	}
}

func TestSourcePathsOverlapPermissionErrorsFailClosedWithoutCreateAttempts(t *testing.T) {
	root := sourceOverlapRoot(t)
	source := filepath.Join(root, "source")
	managed := filepath.Join(root, "managed")
	denied := &fs.PathError{Op: "stat", Path: managed, Err: fs.ErrPermission}
	creates := withSourceOverlapFilesystem(t, map[string]string{root: "root", source: "source"}, map[string]error{managed: denied})
	got, err := SourcePathsOverlap(source, managed)
	if err == nil || got || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("permission failure = %t, %v; want fail-closed permission error", got, err)
	}
	if *creates != 0 {
		t.Fatalf("read-only overlap check attempted %d filesystem creates", *creates)
	}
}
