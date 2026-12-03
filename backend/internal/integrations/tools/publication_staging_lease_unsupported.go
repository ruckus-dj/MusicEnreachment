//go:build !windows && !linux && !darwin

package tools

import (
	"errors"
	"os"
)

func TryPublicationStagingLease(*os.File) (bool, error) {
	return false, errors.New("publication staging leases are unsupported")
}

func TryPublicationStagingLeasePath(string) (*os.File, bool, error) {
	return nil, false, errors.New("publication staging leases are unsupported")
}
