//go:build !windows

package deliverydiagnostic

import "syscall"

func statusErrno(error) syscall.Errno { return 0 }
