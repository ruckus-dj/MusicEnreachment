//go:build darwin || linux || windows

package persistence

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestToolsExecutionLeaseUsesReservedPathWithoutOverwriting(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := withToolsExecutionLeaseAtRoot(ctx, filepath.Join(root, "absent"), func() error {
		t.Fatal("callback ran for a missing root")
		return nil
	}); !errors.Is(err, ErrToolsExecutionLeaseUnavailable) {
		t.Fatalf("missing root: %v", err)
	}
	dir := filepath.Join(root, ".staging")
	if err := withToolsExecutionLeaseAtRoot(ctx, root, func() error {
		return nil
	}); err != nil {
		t.Fatalf("initialize lease in existing root: %v", err)
	}
	path := filepath.Join(dir, ".tools-execution")
	if err := os.WriteFile(path, []byte("prior contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := withToolsExecutionLeaseAtRoot(ctx, root, func() error {
		if err := withToolsExecutionLeaseAtRoot(ctx, root, func() error {
			t.Fatal("second callback acquired leased path")
			return nil
		}); !errors.Is(err, ErrToolsExecutionClaimHeld) {
			t.Fatalf("contending lease: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("reuse lease: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "prior contents" {
		t.Fatalf("reused lock altered entry: %q, %v", data, err)
	}
}

func TestToolsExecutionLeaseRejectsLinkedStagingPaths(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		linkStaging bool
	}{
		{name: "staging directory", linkStaging: true},
		{name: "lock file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, ".staging")
			targetDir := filepath.Join(root, "unrelated")
			if err := os.Mkdir(targetDir, 0o700); err != nil {
				t.Fatal(err)
			}
			const name = ".tools-execution"
			target := filepath.Join(targetDir, name)
			if err := os.WriteFile(target, []byte("unrelated"), 0o600); err != nil {
				t.Fatal(err)
			}
			if test.linkStaging {
				err = os.Symlink(targetDir, dir)
			} else {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(target, filepath.Join(dir, name))
			}
			if err != nil {
				t.Skip(err)
			}
			if err := withToolsExecutionLeaseAtRoot(t.Context(), root, func() error {
				t.Fatal("callback ran for a linked lease path")
				return nil
			}); !errors.Is(err, ErrToolsExecutionLeaseUnavailable) {
				t.Fatalf("linked lease path: %v", err)
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != "unrelated" {
				t.Fatalf("linked entry was modified: %q, %v", data, err)
			}
		})
	}
}
