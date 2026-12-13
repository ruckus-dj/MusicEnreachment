package settings

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func resetFilesystemTestTempDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestResetFilesystemPrepareAndRollbackOnlyOwnedEmptyDirectories(t *testing.T) {
	root := resetFilesystemTestTempDir(t)
	fs := NewResetFilesystem()
	path := filepath.Join(root, "analysis")
	var manifest []ResetDirectoryRecord
	if err := fs.PrepareDurable(context.Background(), root, []string{path}, func(record ResetDirectoryRecord) error {
		if record.Phase == "intent" {
			if _, err := os.Lstat(record.Path); !os.IsNotExist(err) {
				t.Fatalf("journal intent must precede mkdir: %v", err)
			}
		}
		manifest = append(manifest, record)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(manifest) != 2 || manifest[0].Path != path || manifest[0].Phase != "intent" || manifest[1].Path != path || manifest[1].Phase != "created" || manifest[1].MTime == nil || manifest[1].SizeBytes == nil {
		t.Fatalf("unexpected durable manifest: %#v", manifest)
	}
	if mtime := *manifest[1].MTime; mtime%int64(time.Microsecond) != 0 {
		t.Fatalf("journaled mtime %d was not normalized to microseconds in nanosecond units", mtime)
	}
	encoded, err := json.Marshal(manifest[1])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 4 || fields["path"] == nil || fields["phase"] == nil || fields["mtime"] == nil || fields["size_bytes"] == nil {
		t.Fatalf("unexpected journal fields: %s", encoded)
	}
	// A sub-microsecond difference is not a different directory version.
	*manifest[1].MTime += int64(time.Microsecond - time.Nanosecond)
	if err := NewResetFilesystem().RollbackManifest(context.Background(), manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("owned empty directory remains: %v", err)
	}
}

func TestResetFilesystemLeavesPreexistingAndPopulatedDirectories(t *testing.T) {
	root := resetFilesystemTestTempDir(t)
	preexisting := filepath.Join(root, "publication")
	if err := os.Mkdir(preexisting, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(preexisting, "keep")
	if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	fs := NewResetFilesystem()
	called := false
	if err := fs.PrepareDurable(context.Background(), root, []string{preexisting}, func(record ResetDirectoryRecord) error {
		called = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("pre-existing directory was journaled")
	}
	if err := fs.RollbackManifest(context.Background(), []ResetDirectoryRecord{{Path: preexisting, Phase: "intent"}}); err == nil {
		t.Fatal("expected rollback to fail without proven ownership")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("pre-existing data was changed: %v", err)
	}

	owned := filepath.Join(root, "checks")
	var ownedManifest []ResetDirectoryRecord
	if err := fs.PrepareDurable(context.Background(), root, []string{owned}, func(record ResetDirectoryRecord) error {
		ownedManifest = append(ownedManifest, record)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(owned, "foreign"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fs.RollbackManifest(context.Background(), ownedManifest); err == nil {
		t.Fatal("expected populated owned directory to be retained")
	}
	if _, err := os.Stat(filepath.Join(owned, "foreign")); err != nil {
		t.Fatalf("populated directory was changed: %v", err)
	}
}

func TestResetFilesystemDurableManifestSurvivesNewHelper(t *testing.T) {
	root := resetFilesystemTestTempDir(t)
	created := filepath.Join(root, "output", "analysis")
	var manifest []ResetDirectoryRecord
	filesystem := NewResetFilesystem()
	if err := filesystem.PrepareDurable(context.Background(), filepath.Join(root, "output"), []string{filepath.Join(root, "output"), created}, func(record ResetDirectoryRecord) error {
		manifest = append(manifest, record)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []ResetDirectoryRecord{
		{Path: filepath.Join(root, "output"), Phase: "intent"},
		{Path: filepath.Join(root, "output"), Phase: "created"},
		{Path: created, Phase: "intent"},
		{Path: created, Phase: "created"},
	}
	if len(manifest) != len(want) {
		t.Fatalf("expected durable intent/result pairs for both created paths, got %#v", manifest)
	}
	for i := range want {
		if manifest[i].Path != want[i].Path || manifest[i].Phase != want[i].Phase {
			t.Fatalf("manifest[%d] = %#v, want %#v", i, manifest[i], want[i])
		}
	}
	// A fresh helper can remove the unchanged leaf but cannot prove parent
	// ownership after child creation changed its directory entries.
	if err := NewResetFilesystem().RollbackManifest(context.Background(), manifest); err != nil {
		t.Fatalf("fresh-helper rollback could not verify the output/analysis directories: %v", err)
	}
	if _, err := os.Lstat(created); !os.IsNotExist(err) {
		t.Fatalf("recovered output leaf remains: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "output")); err != nil {
		t.Fatalf("ambiguous parent was not preserved: %v", err)
	}
}

func TestResetFilesystemDoesNotRemoveDirectoryAfterMetadataMismatch(t *testing.T) {
	root := resetFilesystemTestTempDir(t)
	path := filepath.Join(root, "output")
	var manifest []ResetDirectoryRecord
	if err := NewResetFilesystem().PrepareDurable(context.Background(), path, []string{path}, func(record ResetDirectoryRecord) error {
		manifest = append(manifest, record)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(root, "original-output")
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	changed := time.Unix(1_000_000, 0)
	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	if err := NewResetFilesystem().RollbackManifest(context.Background(), manifest); err == nil {
		t.Fatal("expected replacement metadata to fail closed")
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Fatalf("replacement directory was removed: %v", err)
	}
	if info, err := os.Stat(backup); err != nil || !info.IsDir() {
		t.Fatalf("original directory backup was not retained: %v", err)
	}
}

func TestResetFilesystemPlansMissingAncestorChainAndRejectsOtherParents(t *testing.T) {
	base := resetFilesystemTestTempDir(t)
	existing := filepath.Join(base, "existing")
	if err := os.Mkdir(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(existing, "missing", "output")
	filesystem := NewResetFilesystem()
	planned, err := filesystem.PlannedDirectories(root, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(planned) != 2 || planned[0] != filepath.Join(existing, "missing") || planned[1] != root {
		t.Fatalf("planned directories = %v", planned)
	}
	var manifest []ResetDirectoryRecord
	if err := filesystem.PrepareDurable(context.Background(), root, []string{root}, func(record ResetDirectoryRecord) error {
		manifest = append(manifest, record)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := filesystem.RollbackManifestForRoot(context.Background(), root, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("unchanged leaf remains: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(existing, "missing")); err != nil {
		t.Fatalf("ambiguous planned ancestor was not preserved: %v", err)
	}
	if err := filesystem.RollbackManifestForRoot(context.Background(), root, []ResetDirectoryRecord{{Path: filepath.Join(base, "unrelated"), Phase: "created"}}); err == nil {
		t.Fatal("manifest with an unrelated parent was accepted")
	}
}

func TestResetFilesystemRollbackDoesNotFollowReplacedAncestor(t *testing.T) {
	root := resetFilesystemTestTempDir(t)
	parent := filepath.Join(root, "output")
	path := filepath.Join(parent, "analysis")
	filesystem := NewResetFilesystem()
	var manifest []ResetDirectoryRecord
	if err := filesystem.PrepareDurable(t.Context(), parent, []string{path}, func(record ResetDirectoryRecord) error {
		manifest = append(manifest, record)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(root, "moved")
	if err := os.Rename(parent, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, parent); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	if err := filesystem.RollbackManifestForRoot(t.Context(), parent, manifest); err == nil {
		t.Fatal("expected a warning for the replaced output path")
	}
	if _, err := os.Stat(filepath.Join(moved, "analysis")); err != nil {
		t.Fatalf("rollback followed the replaced ancestor: %v", err)
	}
}

func TestResetFilesystemPrepareDoesNotFollowLogicalAreaSymlink(t *testing.T) {
	root, foreign := resetFilesystemTestTempDir(t), resetFilesystemTestTempDir(t)
	link := filepath.Join(root, "analysis")
	if err := os.Symlink(foreign, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	if err := NewResetFilesystem().PrepareDurable(t.Context(), root, []string{filepath.Join(link, "child")}, func(record ResetDirectoryRecord) error {
		t.Fatalf("journaled a path through a symlink: %+v", record)
		return nil
	}); err == nil {
		t.Fatal("expected preparation to refuse the symlink")
	}
	if _, err := os.Stat(filepath.Join(foreign, "child")); !os.IsNotExist(err) {
		t.Fatalf("preparation followed a logical area symlink: %v", err)
	}
}
