package sourcefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type ownedOutputHandle interface {
	Stat(context.Context) (fs.FileInfo, error)
	Close() error
}

func TestOutputDirectoryReadDirLimit(t *testing.T) {
	t.Parallel()
	path := canonicalTempDir(t)
	root := openOutputRenameRoot(t, path)
	t.Cleanup(func() { _ = root.Close() })
	reader, ok := root.(OutputDirectoryLimitedReader)
	if !ok {
		t.Fatal("native output directory does not support bounded enumeration")
	}
	ctx := t.Context()
	if got, err := reader.ReadDirLimit(ctx, 1); err != nil || len(got) != 0 {
		t.Fatalf("read empty directory = %v, %v", got, err)
	}
	for i := range 32 {
		name := filepath.Join(path, fmt.Sprintf("entry-%02d", i))
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first, err := reader.ReadDirLimit(ctx, 3)
	if err != nil || len(first) != 3 {
		t.Fatalf("limited read = %v, %v", first, err)
	}
	second, err := reader.ReadDirLimit(ctx, 3)
	if err != nil || !slices.Equal(first, second) {
		t.Fatalf("second read = %v, %v; want a fresh read of %v", second, err, first)
	}
	if got, err := reader.ReadDirLimit(ctx, 64); err != nil || len(got) != 32 {
		t.Fatalf("read to exhaustion returned %d entries, %v", len(got), err)
	}
	if got, err := root.(OutputDirectoryReader).ReadDir(ctx); err != nil || len(got) != 32 {
		t.Fatalf("unlimited read returned %d entries, %v", len(got), err)
	}
}

func TestOwnedOutputCreation(t *testing.T) {
	t.Parallel()

	for _, wrapped := range []bool{false, true} {
		label := "native"
		if wrapped {
			label = "wrapped"
		}
		t.Run(label, func(t *testing.T) {
			ctx := t.Context()
			path := canonicalTempDir(t)
			root := openOutputRenameRoot(t, path)
			t.Cleanup(func() { _ = root.Close() })
			if wrapped {
				root = outputDirectoryWrapper{root}
			}

			dir, outcome, err := CreateOwnedDirectory(ctx, root, "stage")
			if dir == nil || outcome != CreationCreated || err != nil {
				t.Fatalf("directory creation = %v, %v, %v", dir, outcome, err)
			}
			t.Cleanup(func() { _ = dir.Close() })
			if wrapped {
				dir = outputDirectoryWrapper{dir}
			}
			file, outcome, err := CreateOwnedRegular(ctx, dir, "candidate")
			if file == nil || outcome != CreationCreated || err != nil {
				t.Fatalf("file creation = %v, %v, %v", file, outcome, err)
			}
			if _, err := file.Write(ctx, []byte("unchanged")); err != nil {
				_ = file.Close()
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}

			collision, outcome, err := CreateOwnedDirectory(ctx, root, "stage")
			if collision != nil || outcome != CreationNotCreated || !errors.Is(err, fs.ErrExist) {
				t.Fatalf("directory collision = %v, %v, %v", collision, outcome, err)
			}
			file, outcome, err = CreateOwnedRegular(ctx, dir, "candidate")
			if file != nil || outcome != CreationNotCreated || !errors.Is(err, fs.ErrExist) {
				t.Fatalf("file collision = %v, %v, %v", file, outcome, err)
			}
			if got, err := os.ReadFile(filepath.Join(path, "stage", "candidate")); err != nil || string(got) != "unchanged" {
				t.Fatalf("existing file after collisions = %q, %v", got, err)
			}
		})
	}
}

func TestOwnedOutputCreationCanceledAfterNativeCreate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		create func(context.Context, OutputDirectory, string) (ownedOutputHandle, CreationOutcome, error)
		isDir  bool
	}{
		{name: "directory", isDir: true, create: func(ctx context.Context, parent OutputDirectory, name string) (ownedOutputHandle, CreationOutcome, error) {
			return CreateOwnedDirectory(ctx, parent, name)
		}},
		{name: "regular", create: func(ctx context.Context, parent OutputDirectory, name string) (ownedOutputHandle, CreationOutcome, error) {
			return CreateOwnedRegular(ctx, parent, name)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := canonicalTempDir(t)
			root := openOutputRenameRoot(t, path)
			t.Cleanup(func() { _ = root.Close() })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const name = "candidate"
			ctxAfterCreate := cancelOnOutputExist{Context: ctx, cancel: cancel, path: filepath.Join(path, name)}

			created, outcome, err := tt.create(ctxAfterCreate, root, name)
			if created == nil || outcome != CreationCreated || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled creation = %v, %v, %v", created, outcome, err)
			}
			t.Cleanup(func() { _ = created.Close() })
			info, err := created.Stat(t.Context())
			if err != nil {
				t.Fatalf("stat returned handle: %v", err)
			}
			if info.IsDir() != tt.isDir {
				t.Fatalf("handle is directory = %t, want %t", info.IsDir(), tt.isDir)
			}

			notCreated, outcome, err := tt.create(ctx, root, "not-created")
			if notCreated != nil || outcome != CreationNotCreated || !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-canceled creation = %v, %v, %v", notCreated, outcome, err)
			}
		})
	}
}

// Cancel only once the native create has made the new name visible. This
// exercises the post-create cancellation path without scheduling races.
type cancelOnOutputExist struct {
	context.Context
	cancel context.CancelFunc
	path   string
}

func (ctx cancelOnOutputExist) Err() error {
	if _, err := os.Lstat(ctx.path); err == nil {
		ctx.cancel()
	}
	return ctx.Context.Err()
}

func TestOwnedOutputCreationFallbackDoesNotInferCreationFromName(t *testing.T) {
	t.Parallel()

	path := canonicalTempDir(t)
	root := openOutputRenameRoot(t, path)
	t.Cleanup(func() { _ = root.Close() })
	wantErr := errors.New("create did not report its outcome")
	fallback := failingOutputCreator{OutputDirectory: root, err: wantErr}
	if err := os.Mkdir(filepath.Join(path, "stage"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "candidate"), []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, outcome, err := CreateOwnedDirectory(t.Context(), fallback, "stage")
	if dir != nil || outcome != CreationUnknown || err != wantErr {
		t.Fatalf("unresolved directory creation = %v, %v, %v", dir, outcome, err)
	}
	file, outcome, err := CreateOwnedRegular(t.Context(), fallback, "candidate")
	if file != nil || outcome != CreationUnknown || err != wantErr {
		t.Fatalf("unresolved file creation = %v, %v, %v", file, outcome, err)
	}
}

type failingOutputCreator struct {
	OutputDirectory
	err error
}

func (d failingOutputCreator) CreateDirExclusive(context.Context, string) (OutputDirectory, error) {
	return nil, d.err
}

func (d failingOutputCreator) CreateExclusive(context.Context, string) (OutputFile, error) {
	return nil, d.err
}

func TestOutputCapabilityCreateWriteReadAndExclusive(t *testing.T) {
	ctx := context.Background()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := NewOutputOpener().OpenRoot(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	child, err := dir.OpenOrCreateDir(ctx, "stage")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Close() }()
	file, err := child.CreateExclusive(ctx, "00000000-0000-0000-0000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(ctx, []byte("artifact")); err != nil {
		t.Fatal(err)
	}
	if err := file.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := child.CreateExclusive(ctx, "00000000-0000-0000-0000-000000000001"); err == nil {
		t.Fatal("CreateExclusive succeeded on collision")
	}
	if err := file.BorrowRead(ctx, func(f *os.File) error {
		got, e := io.ReadAll(f)
		if e == nil && string(got) != "artifact" {
			t.Errorf("read %q", got)
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(path, "stage", "00000000-0000-0000-0000-000000000001"))
	if err != nil || string(got) != "artifact" {
		t.Fatalf("created content = %q, %v", got, err)
	}
}

func TestOutputSyncExistingRegularRequiresCurrentVersion(t *testing.T) {
	ctx := t.Context()
	path := canonicalTempDir(t)
	root, err := NewOutputOpener().OpenRoot(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	const name = "candidate"
	filePath := filepath.Join(path, name)
	if err := os.WriteFile(filePath, []byte("contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := root.(OutputMutation).OpenExistingRegular(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	expected, err := file.Stat(ctx)
	if err != nil {
		t.Fatal(err)
	}
	syncer := root.(OutputRegularFileSync)
	if err := syncer.SyncExistingRegular(ctx, name, expected); err != nil {
		t.Fatalf("sync matching regular candidate: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	newTime := expected.ModTime().Add(time.Second)
	if err := os.Chtimes(filePath, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if err := syncer.SyncExistingRegular(ctx, name, expected); err == nil {
		t.Fatal("sync accepted a candidate with a changed mtime")
	}
}

func TestOutputDirectoryCreateDirExclusive(t *testing.T) {
	ctx := context.Background()
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := NewOutputOpener().OpenRoot(ctx, rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	child, err := root.CreateDirExclusive(ctx, "exclusive")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Close() }()
	if _, err := root.CreateDirExclusive(ctx, "exclusive"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second CreateDirExclusive error = %v, want fs.ErrExist", err)
	}
	if err := root.VerifyChild(ctx, "exclusive"); err != nil {
		t.Fatal(err)
	}
}

func TestOutputDirectoryVerifyChildChecksTypeWithoutFollowingLinks(t *testing.T) {
	ctx := context.Background()
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := NewOutputOpener().OpenRoot(ctx, rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	child, err := root.CreateDirExclusive(ctx, "child")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Close() }()
	if err := root.VerifyChild(ctx, "child"); err != nil {
		t.Fatalf("VerifyChild rejected an existing directory: %v", err)
	}
	if err := os.Rename(filepath.Join(rootPath, "child"), filepath.Join(rootPath, "moved-child")); err != nil {
		t.Fatal(err)
	}
	if err := root.VerifyChild(ctx, "child"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("VerifyChild with missing child: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootPath, "child"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.VerifyChild(ctx, "child"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("VerifyChild with regular child: %v", err)
	}
	if err := os.Symlink(filepath.Join(rootPath, "moved-child"), filepath.Join(rootPath, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := root.VerifyChild(ctx, "link"); !errors.Is(err, ErrLink) && !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("VerifyChild with linked child: %v", err)
	}
}

func TestOutputDirectoryCreateDirExclusiveCanceledBeforeCreate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := NewOutputOpener().OpenRoot(context.Background(), rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.CreateDirExclusive(ctx, "not-created"); !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateDirExclusive error = %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(filepath.Join(rootPath, "not-created")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("canceled call left an entry: %v", err)
	}
}

func TestOutputDirectoryCreateDirExclusiveRejectsUnsafeComponents(t *testing.T) {
	ctx := context.Background()
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := NewOutputOpener().OpenRoot(ctx, rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "nul\x00byte"} {
		if _, err := root.CreateDirExclusive(ctx, name); err == nil {
			t.Errorf("CreateDirExclusive(%q) succeeded", name)
		}
	}
}

func TestOutputCapabilityVerifyChecksConfiguredPathWithoutFollowingLinks(t *testing.T) {
	ctx := context.Background()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "output")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := NewOutputOpener().OpenRoot(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	if err := os.Rename(path, path+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := dir.Verify(ctx); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Verify with missing root: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := dir.Verify(ctx); err != nil {
		t.Fatalf("Verify does not compare the reopened directory with the original handle: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+"-moved", path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := dir.Verify(ctx); !errors.Is(err, ErrLink) && !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("Verify with linked root: %v", err)
	}
}
