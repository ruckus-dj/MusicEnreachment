package testerrno

import "golang.org/x/sys/windows"

// Go's synthetic EACCES and EIO on Windows are not native filesystem codes.
const (
	AccessDenied = windows.ERROR_ACCESS_DENIED
	DeviceIO     = windows.ERROR_IO_DEVICE
)
