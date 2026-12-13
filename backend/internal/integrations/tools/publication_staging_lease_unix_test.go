//go:build linux || darwin

package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTryPublicationStagingLeaseIsExclusiveUntilClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "staging.lock")
	first, acquired, err := TryPublicationStagingLeasePath(path)
	if err != nil || !acquired {
		t.Fatalf("first lease = (%v, %v), want acquired", acquired, err)
	}
	if second, acquired, err := TryPublicationStagingLeasePath(path); err != nil || acquired {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("second lease = (%v, %v), want conflict", acquired, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, acquired, err := TryPublicationStagingLeasePath(path)
	if err != nil || !acquired {
		t.Fatalf("lease after close = (%v, %v), want acquired", acquired, err)
	}
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTryPublicationStagingLeaseOnOpenFileConflictsWithPathLease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "staging.lock")
	first, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	acquired, err := TryPublicationStagingLease(first)
	if err != nil || !acquired {
		t.Fatalf("TryPublicationStagingLease() = (%v, %v), want acquired", acquired, err)
	}
	if second, acquired, err := TryPublicationStagingLeasePath(path); err != nil || acquired {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("path lease against open lease = (%v, %v), want conflict", acquired, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, acquired, err := TryPublicationStagingLeasePath(path)
	if err != nil || !acquired {
		t.Fatalf("path lease after open lease close = (%v, %v), want acquired", acquired, err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTryOpenPublicationStagingLeaseReturnsNilWhenBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "staging.lock")
	first, err := TryOpenPublicationStagingLease(path)
	if err != nil || first == nil {
		t.Fatalf("first lease = (%v, %v), want acquired", first, err)
	}
	if second, err := TryOpenPublicationStagingLease(path); err != nil || second != nil {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("busy lease = (%v, %v), want nil without error", second, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := TryOpenPublicationStagingLease(path)
	if err != nil || third == nil {
		t.Fatalf("lease after close = (%v, %v), want acquired", third, err)
	}
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTryPublicationStagingLeasePathRejectsNonRegularEntries(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.lock")
	if err := os.WriteFile(target, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, dir} {
		if file, acquired, err := TryPublicationStagingLeasePath(path); file != nil || acquired || err == nil {
			t.Fatalf("TryPublicationStagingLeasePath(%s) = (%v, %v, %v), want rejection", path, file, acquired, err)
		}
	}
}
