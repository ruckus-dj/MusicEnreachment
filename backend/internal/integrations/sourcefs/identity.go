package sourcefs

import (
	"context"
	"errors"
	"os"
)

// RegularFileIdentity returns the durable identity of the object referenced by
// an opened regular file. The identity is read from the pinned handle, not a
// pathname, so it remains stable across renames of the visible name.
func RegularFileIdentity(ctx context.Context, file RegularFile) (DirectoryIdentity, error) {
	if file == nil {
		return DirectoryIdentity{}, errors.New("source file is required")
	}
	var identity DirectoryIdentity
	err := file.Borrow(ctx, func(handle *os.File) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		identity, err = regularFileIdentity(handle)
		if err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return DirectoryIdentity{}, err
	}
	return identity, nil
}
