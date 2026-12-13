package sourcefs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeCompareComponentsUnicodeAndCleanup(t *testing.T) {
	root, path := openNamespaceProbeRoot(t)
	for _, pair := range [][2]string{
		{"музыка.flac", "музыка.flac"},
		{"café.flac", "café.flac"},
		{"музыка.flac", "音楽.flac"},
		{"café.flac", "cafe\u0301.flac"},
	} {
		got, err := NativeCompareComponentsIn(context.Background(), root, pair[0], pair[1])
		if err != nil {
			t.Fatalf("NativeCompareComponentsIn(%q, %q): %v", pair[0], pair[1], err)
		}
		want := nativeLookupEquivalent(t, pair[0], pair[1])
		if got != want {
			t.Errorf("NativeCompareComponentsIn(%q, %q) = %t, native lookup = %t", pair[0], pair[1], got, want)
		}
		if pair[0] == pair[1] && !got {
			t.Errorf("same component %q was not equivalent", pair[0])
		}
		if pair[0] == "музыка.flac" && pair[1] == "音楽.flac" && got {
			t.Errorf("unrelated Unicode components unexpectedly equivalent")
		}
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("probe left scratch entries behind: %v", entries)
	}
}

func TestNativeCompareComponentsInUsesPinnedNamespaceParent(t *testing.T) {
	ctx := context.Background()
	root, rootPath := openNamespaceProbeRoot(t)
	parent, err := root.CreateDirExclusive(ctx, "release")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = parent.Close() }()
	parentPath := filepath.Join(rootPath, "release")
	livePath := filepath.Join(parentPath, "track.flac")
	if err := os.WriteFile(livePath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	parentHooks := &namespaceProbeHooks{rootPath: parentPath}
	target := &namespaceProbeOutput{OutputDirectory: parent, hooks: parentHooks}
	if equivalent, err := NativeCompareComponentsIn(ctx, target, "track.flac", "track.flac"); err != nil || !equivalent {
		t.Fatalf("NativeCompareComponentsIn = (%t, %v)", equivalent, err)
	}
	if filepath.Dir(parentHooks.scratchPath) != parentPath || parentHooks.createCount != 3 {
		t.Fatalf("probe scratch = %q, file creates = %d", parentHooks.scratchPath, parentHooks.createCount)
	}
	entries, err := os.ReadDir(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "track.flac" {
		t.Fatalf("unexpected live namespace entries: %v", entries)
	}
	if data, err := os.ReadFile(livePath); err != nil || string(data) != "keep" {
		t.Fatalf("existing track changed: data=%q err=%v", data, err)
	}
}

func TestNativeComponentOccupiedUsesNativeLookupWithoutFollowingLinks(t *testing.T) {
	root, rootPath := openNamespaceProbeRoot(t)
	if err := os.WriteFile(filepath.Join(rootPath, "Track.ogg"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(rootPath, "Release"), 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, name string, want bool) {
		t.Helper()
		if got, err := NativeComponentOccupied(context.Background(), root, name); err != nil || got != want {
			t.Errorf("NativeComponentOccupied(%q) = (%t, %v), want (%t, nil)", name, got, err, want)
		}
	}
	check(t, "Track.ogg", true)
	check(t, "Release", true)
	check(t, "missing", false)
	_, aliasErr := os.Lstat(filepath.Join(rootPath, "TRACK.OGG"))
	if aliasErr != nil && !errors.Is(aliasErr, os.ErrNotExist) {
		t.Fatal(aliasErr)
	}
	check(t, "TRACK.OGG", aliasErr == nil)
	t.Run("dangling link", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(rootPath, "missing"), filepath.Join(rootPath, "Link")); err != nil {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		check(t, "Link", true)
	})
}

func nativeLookupEquivalent(t *testing.T, a, b string) bool {
	t.Helper()
	root := t.TempDir()
	first, err := os.OpenFile(filepath.Join(root, a), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("create native lookup candidate %q: %v", a, err)
	}
	defer func() { _ = first.Close() }()
	second, err := os.OpenFile(filepath.Join(root, b), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrExist) {
		return true
	}
	if err != nil {
		t.Fatalf("create native lookup candidate %q: %v", b, err)
	}
	defer func() { _ = second.Close() }()
	return false
}

func TestNativeCompareComponentsInvalidNames(t *testing.T) {
	root, _ := openNamespaceProbeRoot(t)
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "a:b", "a\x00b", string([]byte{0xff})} {
		if _, err := NativeCompareComponentsIn(context.Background(), root, name, "ok"); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("invalid component %q error = %v", name, err)
		}
	}
}

func TestNativeCompareComponentsCanceledContextCleansScratch(t *testing.T) {
	root, path := openNamespaceProbeRoot(t)
	foreign := filepath.Join(path, "foreign")
	if err := os.WriteFile(foreign, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NativeCompareComponentsIn(ctx, root, "один", "два"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe error = %v", err)
	}
	if data, err := os.ReadFile(foreign); err != nil || string(data) != "keep" {
		t.Fatalf("foreign entry changed: data=%q err=%v", data, err)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "foreign" {
		t.Fatalf("unexpected root entries after canceled probe: %v", entries)
	}
}

func TestNativeCompareComponentsCancellationAndCreateFailureCleanup(t *testing.T) {
	tests := []struct {
		name              string
		cancelAfterDir    bool
		cancelAfterCreate int
		failCreateAt      int
		wantCanceled      bool
		wantCreateFailure bool
	}{
		{name: "after scratch creation", cancelAfterDir: true, wantCanceled: true},
		{name: "after first file creation", cancelAfterCreate: 1, wantCanceled: true},
		{name: "after second file creation", cancelAfterCreate: 2, wantCanceled: true},
		{name: "second file creation failure", failCreateAt: 2, wantCreateFailure: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, path := openNamespaceProbeRoot(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var injected = errors.New("injected second create failure")
			hooks := &namespaceProbeHooks{
				cancel:            cancel,
				cancelAfterDir:    test.cancelAfterDir,
				cancelAfterCreate: test.cancelAfterCreate,
				failCreateAt:      test.failCreateAt,
				injectedCreateErr: injected,
			}
			wrapped := &namespaceProbeOutput{OutputDirectory: root, hooks: hooks}
			_, err := NativeCompareComponentsIn(ctx, wrapped, "A.flac", "Б.flac")
			switch {
			case test.wantCanceled && !errors.Is(err, context.Canceled):
				t.Fatalf("expected cancellation, got %v", err)
			case test.wantCreateFailure && !errors.Is(err, injected):
				t.Fatalf("expected injected create error, got %v", err)
			case !test.wantCanceled && !test.wantCreateFailure && err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
			entries, readErr := os.ReadDir(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("owned scratch entries remain: %v (probe error %v)", entries, err)
			}
		})
	}
}

func TestNativeCompareComponentsCleanupPreservesForeignScratchEntry(t *testing.T) {
	root, path := openNamespaceProbeRoot(t)
	hooks := &namespaceProbeHooks{rootPath: path, foreignName: "foreign"}
	wrapped := &namespaceProbeOutput{OutputDirectory: root, hooks: hooks}
	if equivalent, err := NativeCompareComponentsIn(context.Background(), wrapped, "A.flac", "foreign"); equivalent || err == nil {
		t.Fatalf("unexpected second-name collision = (%t, %v), want no result and cleanup error", equivalent, err)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("expected retained scratch directory, got %v", entries)
	}
	foreign := filepath.Join(path, entries[0].Name(), "foreign")
	if data, err := os.ReadFile(foreign); err != nil || string(data) != "keep" {
		t.Fatalf("foreign scratch entry changed: data=%q err=%v", data, err)
	}
}

func TestNativeCompareComponentsCleanupPreservesScratchReplacement(t *testing.T) {
	root, path := openNamespaceProbeRoot(t)
	moved := filepath.Join(path, "moved-scratch")
	injected := errors.New("injected second create failure")
	hooks := &namespaceProbeHooks{
		rootPath:          path,
		failCreateAt:      2,
		injectedCreateErr: injected,
		afterScratchClose: func(scratchPath string) {
			if err := os.Rename(scratchPath, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(scratchPath, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	}
	wrapped := &namespaceProbeOutput{OutputDirectory: root, hooks: hooks}
	equivalent, err := NativeCompareComponentsIn(context.Background(), wrapped, "A.flac", "B.flac")
	if equivalent || !errors.Is(err, injected) || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("probe with replaced scratch = (%t, %v), want original and missing marker errors", equivalent, err)
	}
	entries, err := os.ReadDir(hooks.scratchPath)
	if err != nil || len(entries) != 0 {
		t.Errorf("empty replacement not preserved: entries=%v err=%v", entries, err)
	}
	entries, err = os.ReadDir(moved)
	if err != nil || len(entries) != 1 {
		t.Errorf("moved scratch should retain only its marker: entries=%v err=%v", entries, err)
	}
}

func TestNativeCompareComponentsDoesNotAdoptCollidingScratch(t *testing.T) {
	root, path := openNamespaceProbeRoot(t)
	hooks := &namespaceProbeHooks{rootPath: path, collideScratch: true}
	wrapped := &namespaceProbeOutput{OutputDirectory: root, hooks: hooks}
	if equivalent, err := NativeCompareComponentsIn(context.Background(), wrapped, "A.flac", "A.flac"); !equivalent || err != nil {
		t.Fatalf("probe after directory collision = (%t, %v)", equivalent, err)
	}
	entries, err := os.ReadDir(path)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("expected only the preexisting scratch directory, got %v, %v", entries, err)
	}
	if data, err := os.ReadFile(filepath.Join(path, entries[0].Name(), "marker")); err != nil || string(data) != "keep" {
		t.Fatalf("preexisting scratch changed: data=%q err=%v", data, err)
	}
}

func TestNativeCompareComponentsDoesNotAdoptCollidingProbeSource(t *testing.T) {
	root, path := openNamespaceProbeRoot(t)
	hooks := &namespaceProbeHooks{rootPath: path, collideSource: true}
	wrapped := &namespaceProbeOutput{OutputDirectory: root, hooks: hooks}
	if equivalent, err := NativeCompareComponentsIn(context.Background(), wrapped, "A.flac", "A.flac"); equivalent || !errors.Is(err, os.ErrExist) {
		t.Fatalf("unexpected first-name collision = (%t, %v), want no result and collision error", equivalent, err)
	}
	if data, err := os.ReadFile(filepath.Join(hooks.scratchPath, "A.flac")); err != nil || string(data) != "keep" {
		t.Fatalf("preexisting probe source changed: data=%q err=%v", data, err)
	}
}

type namespaceProbeHooks struct {
	cancel            context.CancelFunc
	cancelAfterDir    bool
	cancelAfterCreate int
	failCreateAt      int
	injectedCreateErr error
	createCount       int
	rootPath          string
	scratchPath       string
	foreignName       string
	collideScratch    bool
	collideSource     bool
	afterScratchClose func(string)
}

type namespaceProbeOutput struct {
	OutputDirectory
	hooks *namespaceProbeHooks
}

func (d *namespaceProbeOutput) CreateDirExclusive(ctx context.Context, name string) (OutputDirectory, error) {
	if d.hooks.collideScratch {
		d.hooks.collideScratch = false
		path := filepath.Join(d.hooks.rootPath, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(path, "marker"), []byte("keep"), 0o600); err != nil {
			return nil, err
		}
	}
	child, err := d.OutputDirectory.CreateDirExclusive(ctx, name)
	if err == nil && d.hooks.rootPath != "" && d.hooks.scratchPath == "" {
		d.hooks.scratchPath = filepath.Join(d.hooks.rootPath, name)
	}
	if err == nil && d.hooks.cancelAfterDir {
		d.hooks.cancel()
	}
	if err != nil {
		return nil, err
	}
	return &namespaceProbeOutput{OutputDirectory: child, hooks: d.hooks}, nil
}

func (d *namespaceProbeOutput) CreateExclusive(ctx context.Context, name string) (OutputFile, error) {
	d.hooks.createCount++
	if d.hooks.collideSource && d.hooks.createCount == 1 {
		if err := os.WriteFile(filepath.Join(d.hooks.scratchPath, name), []byte("keep"), 0o600); err != nil {
			return nil, err
		}
	}
	if d.hooks.failCreateAt == d.hooks.createCount {
		return nil, d.hooks.injectedCreateErr
	}
	file, err := d.OutputDirectory.CreateExclusive(ctx, name)
	if err == nil && d.hooks.foreignName != "" && d.hooks.createCount == 1 {
		if writeErr := os.WriteFile(filepath.Join(d.hooks.scratchPath, d.hooks.foreignName), []byte("keep"), 0o600); writeErr != nil {
			_ = file.Close()
			return nil, writeErr
		}
	}
	if err == nil && d.hooks.cancelAfterCreate == d.hooks.createCount {
		d.hooks.cancel()
	}
	return file, err
}

func (d *namespaceProbeOutput) OpenExistingDir(ctx context.Context, name string) (OutputDirectory, error) {
	return d.OutputDirectory.(OutputDirectoryTraversal).OpenExistingDir(ctx, name)
}

func (d *namespaceProbeOutput) OpenExistingRegular(ctx context.Context, name string) (RegularFile, error) {
	return d.OutputDirectory.(OutputMutation).OpenExistingRegular(ctx, name)
}

func (d *namespaceProbeOutput) Close() error {
	err := d.OutputDirectory.Close()
	if err == nil && d.hooks.afterScratchClose != nil {
		d.hooks.afterScratchClose(d.hooks.scratchPath)
	}
	return err
}

func (d *namespaceProbeOutput) RemoveOwnedRegular(ctx context.Context, name string, expected os.FileInfo) error {
	return d.OutputDirectory.(OutputCleanup).RemoveOwnedRegular(ctx, name, expected)
}

func (d *namespaceProbeOutput) RemoveEmptyChildDir(ctx context.Context, name string) error {
	return d.OutputDirectory.(OutputCleanup).RemoveEmptyChildDir(ctx, name)
}

func openNamespaceProbeRoot(t *testing.T) (OutputDirectory, string) {
	t.Helper()
	path := t.TempDir()
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	path = canonical
	root, err := NewOutputOpener().OpenRoot(context.Background(), path)
	if errors.Is(err, ErrUnsupported) {
		t.Skipf("native output filesystem capabilities unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Errorf("close output root: %v", err)
		}
	})
	return root, path
}
