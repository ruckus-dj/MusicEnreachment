//go:build windows

package tools

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// TryPublicationStagingLease cannot upgrade an already-open Windows handle to
// an exclusive share mode. Callers must acquire the lease by pathname so the
// returned handle can be inherited by the publication writer.
func TryPublicationStagingLease(*os.File) (bool, error) {
	return false, ErrPublicationStagingLeaseRequiresPath
}

// TryPublicationStagingLeasePath opens or creates the lock file at path with
// an exclusive share mode. Windows checks sharing only when a handle is opened;
// an inherited duplicate of this handle therefore keeps the file unshareable
// after the original process exits, without blocking the writer's own
// already-open data handle.
func TryPublicationStagingLeasePath(path string) (*os.File, bool, error) {
	if path == "" {
		return nil, false, errors.New("publication staging lease path is required")
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, false, fmt.Errorf("encode publication staging lease path: %w", err)
	}
	handle, err := windows.CreateFile(
		name,
		windows.GENERIC_READ|windows.GENERIC_WRITE|windows.DELETE,
		0,
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("open publication staging lease: %w", err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		_ = windows.CloseHandle(handle)
		return nil, false, fmt.Errorf("inspect publication staging lease: %w", err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DEVICE != 0 {
		_ = windows.CloseHandle(handle)
		return nil, false, fmt.Errorf("publication staging lease %q must be a regular file, not a reparse point or directory", path)
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = windows.CloseHandle(handle)
		return nil, false, errors.New("create publication staging lease file")
	}
	return file, true, nil
}
