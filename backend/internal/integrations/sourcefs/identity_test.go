package sourcefs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRegularFileIdentitySurvivesRename(t *testing.T) {
	ctx := context.Background()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	before := filepath.Join(directory, "before")
	after := filepath.Join(directory, "after")
	if err := os.WriteFile(before, []byte("identity witness"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := NewOpener().OpenRoot(ctx, directory)
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skip("platform does not support pinned read-only directories")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	file, err := root.OpenRegular(ctx, "before")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})

	initial, err := RegularFileIdentity(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Platform == "" || initial.Volume == "" || initial.FileID == "" {
		t.Fatalf("RegularFileIdentity() = %+v, want complete identity", initial)
	}
	if err := os.Rename(before, after); err != nil {
		t.Fatal(err)
	}
	renamed, err := RegularFileIdentity(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if renamed != initial {
		t.Fatalf("identity after rename = %+v, want unchanged %+v", renamed, initial)
	}
}

func TestRegularFileIdentityRejectsMissingFile(t *testing.T) {
	if _, err := RegularFileIdentity(context.Background(), nil); err == nil {
		t.Fatal("RegularFileIdentity(nil) succeeded")
	}
}

func TestRegularFileIdentityHonorsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(path, []byte("context witness"), 0o600); err != nil {
		t.Fatal(err)
	}
	handle, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	file := newRegularFile(handle)
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := RegularFileIdentity(ctx, file); !errors.Is(err, context.Canceled) {
		t.Fatalf("RegularFileIdentity(canceled) error = %v, want context.Canceled", err)
	}
}
