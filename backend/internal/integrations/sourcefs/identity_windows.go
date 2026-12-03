//go:build windows

package sourcefs

import (
	"os"

	"golang.org/x/sys/windows"
)

func regularFileIdentity(handle *os.File) (DirectoryIdentity, error) {
	if handle == nil {
		return DirectoryIdentity{}, ErrNotRegular
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(handle.Fd()), &info); err != nil {
		return DirectoryIdentity{}, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DEVICE != 0 {
		return DirectoryIdentity{}, ErrNotRegular
	}
	return windowsOutputIdentity(info), nil
}
