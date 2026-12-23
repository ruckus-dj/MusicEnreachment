//go:build linux || darwin || windows

package tools

import (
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
