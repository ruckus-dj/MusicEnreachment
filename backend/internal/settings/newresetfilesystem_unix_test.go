//go:build darwin || linux

package settings

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResetFilesystemPreservesOutputDirectoryPermissions(t *testing.T) {
	t.Parallel()

	base := resetFilesystemTestTempDir(t)
	reference := filepath.Join(base, "reference")
	if err := os.Mkdir(reference, 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(reference)
	if err != nil {
		t.Fatal(err)
	}
	want := info.Mode().Perm()

	ancestor := filepath.Join(base, "ancestor")
	root := filepath.Join(ancestor, "output")
	area := filepath.Join(root, "publication")
	if err := NewResetFilesystem().PrepareDurable(t.Context(), root, []string{area}, func(ResetDirectoryRecord) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{ancestor, root, area} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s: mode = %04o; want %04o (0755 subject to umask)", path, got, want)
		}
	}
}
