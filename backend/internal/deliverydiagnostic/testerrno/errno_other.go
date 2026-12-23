//go:build !windows

package testerrno

import "syscall"

const (
	AccessDenied = syscall.EACCES
	DeviceIO     = syscall.EIO
)
