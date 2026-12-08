package tools

import "os"

func TryOpenPublicationStagingLease(path string) (*os.File, error) {
	lease, acquired, err := TryPublicationStagingLeasePath(path)
	if err != nil || !acquired {
		return nil, err
	}
	return lease, nil
}
