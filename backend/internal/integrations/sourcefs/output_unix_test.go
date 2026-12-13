//go:build linux || darwin

package sourcefs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOwnedDirectoryCreationReportsFailedOpenAfterMkdir(t *testing.T) {
	t.Parallel()

	path := canonicalTempDir(t)
	root := openOutputRenameRoot(t, path).(*unixOutputDir)
	t.Cleanup(func() { _ = root.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root.open = func(int, string, int) (int, error) {
		cancel()
		return -1, unix.EACCES
	}

	dir, outcome, err := CreateOwnedDirectory(ctx, root, "stage")
	if dir != nil || outcome != CreationCreated || !errors.Is(err, unix.EACCES) {
		t.Fatalf("directory creation with failed open = %v, %v, %v", dir, outcome, err)
	}
	info, err := os.Stat(filepath.Join(path, "stage"))
	if err != nil || !info.IsDir() {
		t.Fatalf("mkdir result = %v, %v", info, err)
	}
}

func TestClassifyUnixOutputRenameError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		err         error
		unavailable bool
	}{
		{name: "cross-device", err: unix.EXDEV, unavailable: true},
		{name: "unimplemented", err: unix.ENOSYS, unavailable: true},
		{name: "unsupported", err: unix.ENOTSUP, unavailable: true},
		{name: "invalid argument", err: unix.EINVAL},
		{name: "permission", err: unix.EACCES},
		{name: "busy", err: unix.EBUSY},
		{name: "IO", err: unix.EIO},
		{name: "collision", err: unix.EEXIST},
		{name: "success"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyUnixOutputRenameError(tt.err)
			if tt.unavailable {
				if !errors.Is(got, ErrAtomicInstallUnavailable) || !errors.Is(got, tt.err) {
					t.Fatalf("classified error = %v, want ErrAtomicInstallUnavailable and %v", got, tt.err)
				}
			} else if got != tt.err {
				t.Fatalf("classified error = %v, want unchanged %v", got, tt.err)
			}
		})
	}
}

func TestOutputRenameAcrossFilesystems(t *testing.T) {
	t.Parallel()

	sourcePath := outputRenameRoot(t)
	// Linux commonly provides tmpfs at /dev/shm. Other environments can
	// supply a writable directory on a second filesystem explicitly.
	secondFS := os.Getenv("SOURCEFS_TEST_SECOND_FILESYSTEM")
	if secondFS == "" {
		secondFS = "/dev/shm"
	}
	dir, err := os.MkdirTemp(secondFS, "sourcefs-rename-")
	if err != nil {
		t.Skipf("second writable filesystem unavailable: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("clean second filesystem test directory: %v", err)
		}
	})
	targetPath, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	var sourceStat, targetStat unix.Stat_t
	if err := unix.Stat(sourcePath, &sourceStat); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(targetPath, &targetStat); err != nil {
		t.Fatal(err)
	}
	if sourceStat.Dev == targetStat.Dev {
		t.Skip("test directories are on the same filesystem")
	}

	ctx := t.Context()
	source := openOutputRenameRoot(t, sourcePath)
	defer func() { _ = source.Close() }()
	target := openOutputRenameRoot(t, targetPath)
	defer func() { _ = target.Close() }()
	create := func(parent OutputDirectory, name, content string) fs.FileInfo {
		t.Helper()
		file, err := parent.CreateExclusive(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		if _, err := file.Write(ctx, []byte(content)); err != nil {
			t.Fatal(err)
		}
		info, err := file.Stat(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	candidate := create(source, "candidate", "candidate bytes")
	existing := create(target, "existing", "original target bytes")
	assertCrossDevice := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrAtomicInstallUnavailable) || !errors.Is(err, unix.EXDEV) {
			t.Fatalf("cross-filesystem rename = %v, want ErrAtomicInstallUnavailable and EXDEV", err)
		}
	}

	assertCrossDevice(source.(OutputMutation).RenameNoReplace(
		ctx, source, "candidate", target, "new",
	))
	if _, err := os.Lstat(filepath.Join(targetPath, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed no-replace rename created a target or target could not be inspected: %v", err)
	}

	assertCrossDevice(target.(OutputAtomicReplace).AtomicReplaceExisting(
		ctx, source, "candidate", candidate, "existing", existing,
	))
	for path, want := range map[string]string{
		filepath.Join(sourcePath, "candidate"): "candidate bytes",
		filepath.Join(targetPath, "existing"):  "original target bytes",
	} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s after rejected rename = %q, %v; want %q", path, got, err, want)
		}
	}
}

func TestOutputCapabilityRejectsSymlinkDirectoryAndFinal(t *testing.T) {
	ctx := context.Background()
	rootPath := unixTempDir(t)
	outside := filepath.Join(unixTempDir(t), "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(outside, "foreign")
	if err := os.WriteFile(foreign, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(rootPath, "directory-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, filepath.Join(rootPath, "file-link")); err != nil {
		t.Fatal(err)
	}
	root, err := NewOutputOpener().OpenRoot(ctx, rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.OpenOrCreateDir(ctx, "directory-link"); !errors.Is(err, ErrLink) && !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("OpenOrCreateDir symlink = %v, want a no-follow rejection", err)
	}
	if _, err := root.CreateExclusive(ctx, "file-link"); err == nil {
		t.Fatal("CreateExclusive followed an existing symlink")
	}
	got, err := os.ReadFile(foreign)
	if err != nil || string(got) != "unchanged" {
		t.Fatalf("foreign file after rejected operations = %q, %v", got, err)
	}
}

func TestOutputCreateDirExclusiveDoesNotAdoptSymlink(t *testing.T) {
	ctx := context.Background()
	rootPath := unixTempDir(t)
	outside := unixTempDir(t)
	if err := os.Symlink(outside, filepath.Join(rootPath, "directory-link")); err != nil {
		t.Fatal(err)
	}
	root, err := NewOutputOpener().OpenRoot(ctx, rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if child, err := root.CreateDirExclusive(ctx, "directory-link"); err == nil {
		_ = child.Close()
		t.Fatal("CreateDirExclusive adopted a symlink")
	}
	if child, outcome, err := CreateOwnedDirectory(ctx, root, "directory-link"); child != nil || outcome != CreationNotCreated || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("owned directory creation on link = %v, %v, %v", child, outcome, err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("outside directory changed: entries=%v error=%v", entries, err)
	}
}

func TestOutputCreateDirExclusiveRemainsPrivate(t *testing.T) {
	t.Parallel()

	root, err := NewOutputOpener().OpenRoot(t.Context(), unixTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	child, err := root.CreateDirExclusive(t.Context(), "private")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Close() }()
	info, err := child.Stat(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		t.Errorf("private child has group or other permissions: %04o", mode)
	}
}
