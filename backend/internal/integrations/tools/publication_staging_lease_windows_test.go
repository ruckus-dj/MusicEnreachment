//go:build windows

package tools

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestTryPublicationStagingLeaseRequiresPath(t *testing.T) {
	if _, err := TryPublicationStagingLease(nil); !errors.Is(err, ErrPublicationStagingLeaseRequiresPath) {
		t.Fatalf("TryPublicationStagingLease() error = %v, want path requirement", err)
	}
}

func TestTryOpenPublicationStagingLeaseRejectsReparsePoint(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "staging.lock")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("create reparse point: %v", err)
	}
	if lease, err := TryOpenPublicationStagingLease(path); err == nil || lease != nil {
		if lease != nil {
			_ = lease.Close()
		}
		t.Fatalf("reparse lease = (%v, %v), want rejection", lease, err)
	}
}
