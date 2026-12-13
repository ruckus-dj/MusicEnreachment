//go:build windows

package sourcefs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestClassifyWindowsOutputRenameError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		err     error
		replace bool
		want    error
	}{
		{name: "cross-volume", err: windows.STATUS_NOT_SAME_DEVICE, want: ErrAtomicInstallUnavailable},
		{name: "unsupported", err: windows.STATUS_NOT_SUPPORTED, want: ErrAtomicInstallUnavailable},
		{name: "unsupported device request", err: windows.STATUS_INVALID_DEVICE_REQUEST, want: ErrAtomicInstallUnavailable},
		{name: "invalid parameter", err: windows.STATUS_INVALID_PARAMETER},
		{name: "access denied", err: windows.STATUS_ACCESS_DENIED},
		{name: "sharing violation", err: windows.STATUS_SHARING_VIOLATION},
		{name: "IO", err: windows.STATUS_IO_DEVICE_ERROR},
		{name: "no-replace collision", err: windows.STATUS_OBJECT_NAME_COLLISION, want: fs.ErrExist},
		{name: "replace collision", err: windows.STATUS_OBJECT_NAME_COLLISION, replace: true},
		{name: "success"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyWindowsOutputRenameError(tt.err, tt.replace)
			if tt.want != nil {
				if !errors.Is(got, tt.want) || !errors.Is(got, tt.err) {
					t.Fatalf("classified error = %v, want %v and raw %v", got, tt.want, tt.err)
				}
			} else if got != tt.err {
				t.Fatalf("classified error = %v, want unchanged %v", got, tt.err)
			}
		})
	}
}

func TestWindowsOutputAdapterCreateExclusiveReportsExistingFile(t *testing.T) {
	ctx := context.Background()
	rootPath := t.TempDir()
	const name = "foreign-output.bin"
	want := []byte("foreign file must remain unchanged")
	path := filepath.Join(rootPath, name)
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatal(err)
	}

	root, err := NewOutputOpener().OpenRoot(ctx, rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := root.CreateExclusive(ctx, name); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("CreateExclusive error = %v, want fs.ErrExist", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("existing file changed: got %q, want %q", got, want)
	}
}

func TestWindowsOutputAdapterOpenExistingRegularReportsMissingFile(t *testing.T) {
	ctx := context.Background()
	root, err := NewOutputOpener().OpenRoot(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	mutation := root.(OutputMutation)
	if _, err := mutation.OpenExistingRegular(ctx, "missing-output.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenExistingRegular error = %v, want os.ErrNotExist", err)
	}
}

func TestWindowsOutputAdapterOpenExistingDirReportsMissingDirectory(t *testing.T) {
	ctx := context.Background()
	root, err := NewOutputOpener().OpenRoot(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	traversal := root.(OutputDirectoryTraversal)
	if _, err := traversal.OpenExistingDir(ctx, "missing-directory"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenExistingDir error = %v, want fs.ErrNotExist", err)
	}
}

func TestWindowsOutputAdapterCreateDirExclusiveReportsCollision(t *testing.T) {
	ctx := context.Background()
	root, err := NewOutputOpener().OpenRoot(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	child, err := root.CreateDirExclusive(ctx, "existing-directory")
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if _, err := root.CreateDirExclusive(ctx, "existing-directory"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("CreateDirExclusive error = %v, want fs.ErrExist", err)
	}
}
