//go:build windows

package sourcefs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsOutputExistingLeaseSurvivesOriginalHandleClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := NewOutputOpener().OpenRoot(ctx, rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	opener := dir.(OutputExistingLeaseOpener)
	const name = ".writer"

	if lease, err := opener.TryOpenExistingLease(ctx, name); lease != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("opening absent lease: file=%v err=%v", lease, err)
	}
	file, err := dir.CreateExclusive(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	lease, err := opener.TryOpenExistingLease(ctx, name)
	if err != nil || lease == nil {
		t.Fatalf("acquire existing lease: file=%v err=%v", lease, err)
	}
	defer lease.Close()
	var duplicate windows.Handle
	if err := lease.Borrow(ctx, func(file *os.File) error {
		process := windows.CurrentProcess()
		return windows.DuplicateHandle(process, windows.Handle(file.Fd()), process, &duplicate, 0, true, windows.DUPLICATE_SAME_ACCESS)
	}); err != nil {
		t.Fatal(err)
	}
	leasedCopy := os.NewFile(uintptr(duplicate), "duplicated-lease")
	defer leasedCopy.Close()
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if contender, err := opener.TryOpenExistingLease(ctx, name); contender != nil || err != nil {
		t.Fatalf("duplicate did not hold lease: file=%v err=%v", contender, err)
	}
	if err := leasedCopy.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := opener.TryOpenExistingLease(ctx, name)
	if err != nil || recovered == nil {
		t.Fatalf("lease did not release: file=%v err=%v", recovered, err)
	}
	defer recovered.Close()
	info, err := recovered.Stat(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parentID, err := dir.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := dir.(OutputCleanup).RemoveOwnedRegular(ctx, name, parentID, info); err != nil {
		t.Fatalf("remove exact leased file: %v", err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
	if lease, err := opener.TryOpenExistingLease(ctx, name); lease != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("opening removed lease: file=%v err=%v", lease, err)
	}
}
