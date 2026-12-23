package deliverydiagnostic

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// Handle-relative file operations preserve NTSTATUS rather than a Win32 errno.
func statusErrno(err error) syscall.Errno {
	var status windows.NTStatus
	if !errors.As(err, &status) {
		return 0
	}
	code := status.Errno()
	if code == windows.ERROR_MR_MID_NOT_FOUND {
		return 0 // No corresponding Win32 error.
	}
	return code
}
