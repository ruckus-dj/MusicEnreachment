//go:build darwin || linux || windows

package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

func TestPublicationPreInputCleanupRemovesOnlyAnEmptyDirectory(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"empty", "missing", "nonempty", "link"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			parentPath, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			parent, err := sourcefs.NewOutputOpener().OpenRoot(ctx, parentPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = parent.Close() }()

			name := "private"
			expectedPath := filepath.Join(parentPath, name)
			dir, err := parent.CreateDirExclusive(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			if err := dir.Close(); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "missing":
				if err := os.Remove(expectedPath); err != nil {
					t.Fatal(err)
				}
			case "nonempty":
				if err := os.WriteFile(filepath.Join(expectedPath, "unrelated"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			case "link":
				other := filepath.Join(parentPath, "other")
				if err := os.Rename(expectedPath, other); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, expectedPath); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}

			err = parent.(sourcefs.OutputCleanup).RemoveEmptyChildDir(ctx, name)
			if (mode == "empty") != (err == nil) {
				t.Fatalf("remove empty child %s: %v", mode, err)
			}
			_, statErr := os.Lstat(expectedPath)
			if mode == "empty" || mode == "missing" {
				if !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("directory should not exist: %v", statErr)
				}
			} else if statErr != nil {
				t.Fatalf("unexpected entry was not retained: %v", statErr)
			}
		})
	}
}
