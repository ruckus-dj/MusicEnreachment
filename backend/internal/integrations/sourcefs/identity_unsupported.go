//go:build !linux && !darwin && !windows

package sourcefs

import "os"

func regularFileIdentity(*os.File) (DirectoryIdentity, error) {
	return DirectoryIdentity{}, ErrUnsupported
}
