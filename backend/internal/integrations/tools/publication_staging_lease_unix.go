//go:build linux || darwin

package tools

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// TryPublicationStagingLease attempts a non-blocking exclusive flock on the
// open file. On success the lease remains held until every duplicate of the
// descriptor is closed, including a descriptor inherited by a subprocess.
func TryPublicationStagingLease(file *os.File) (bool, error) {
	if file == nil {
		return false, errors.New("publication staging lease file is required")
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// TryPublicationStagingLeasePath opens or creates the lock file at path and
// attempts a non-blocking exclusive flock on it. The returned file is the
// lease; closing it releases the lock after every inherited duplicate is also
// closed.
func TryPublicationStagingLeasePath(path string) (*os.File, bool, error) {
	if path == "" {
		return nil, false, errors.New("publication staging lease path is required")
	}
	// This legacy pathname entry point requires an authorized parent path.
	// Do not follow a link at the lock name or block opening a special file.
	file, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open publication staging lease: %w", err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, false, errors.Join(errors.New("publication staging lease must be a regular file"), err)
	}
	acquired, err := TryPublicationStagingLease(file)
	if err != nil || !acquired {
		_ = file.Close()
		if err != nil {
			return nil, false, fmt.Errorf("lock publication staging lease: %w", err)
		}
		return nil, false, nil
	}
	return file, true, nil
}
