//go:build linux

package sourcefs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPlan18WriterWitnessWithoutBirthTime(t *testing.T) {
	t.Parallel()

	file, err := os.OpenFile(filepath.Join(t.TempDir(), ".writer"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	// Use a real writable mount. To reproduce on a mount that does not
	// return birth time, point TMPDIR at a disposable test directory there.
	var stat unix.Statx_t
	if err := unix.Statx(int(file.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_BTIME|unix.STATX_INO, &stat); err != nil {
		t.Skipf("cannot sample statx mask on test filesystem: %v", err)
	}
	if stat.Mask&unix.STATX_BTIME != 0 || stat.Mask&unix.STATX_INO == 0 {
		t.Skipf("test filesystem did not return inode without birth time; statx mask %#x", stat.Mask)
	}
	if _, err := ReadStagedFileWitness(file); !errors.Is(err, ErrStagedWitnessUnavailable) {
		t.Fatalf("old staging prerequisite with statx mask %#x: got %v, want unavailable witness", stat.Mask, err)
	}
	t.Logf("reproduced failure on statx mask %#x without STATX_BTIME", stat.Mask)
}
