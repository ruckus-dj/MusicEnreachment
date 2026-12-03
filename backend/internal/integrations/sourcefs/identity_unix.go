//go:build linux || darwin

package sourcefs

import (
	"os"

	"golang.org/x/sys/unix"
)

func regularFileIdentity(handle *os.File) (DirectoryIdentity, error) {
	if handle == nil {
		return DirectoryIdentity{}, ErrNotRegular
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(handle.Fd()), &stat); err != nil {
		return DirectoryIdentity{}, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return DirectoryIdentity{}, ErrNotRegular
	}
	return outputUnixIdentity(stat), nil
}
