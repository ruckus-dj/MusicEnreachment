package sourcefs

import (
	"context"
	"errors"
	"os"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"golang.org/x/sys/windows"
)

func (d *windowsDirectory) removeSourceLeaf(ctx context.Context, name string, expected fileversion.Stamp) (outcome SourceRemovalOutcome, resultErr error) {
	h := windows.InvalidHandle
	err := d.with(ctx, func(parent windows.Handle) error {
		var err error
		h, err = openNativeWithAccess(parent, name, false, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, d.closeHandle)
		return err
	})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SourceRemovalMissingLeaf, err
		}
		return SourceRemovalUnresolved, err
	}

	file := os.NewFile(uintptr(h), name)
	defer func() {
		if err := file.Close(); err != nil {
			outcome = SourceRemovalUnresolved
			resultErr = errors.Join(resultErr, err)
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return SourceRemovalUnresolved, err
	}
	if !info.Mode().IsRegular() {
		return SourceRemovalUnresolved, ErrNotRegular
	}
	if !expected.Matches(info) {
		return SourceRemovalUnresolved, ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		return SourceRemovalUnresolved, err
	}
	if err := markWindowsDelete(h); err != nil {
		return SourceRemovalUnresolved, err
	}
	return SourceRemovalRemoved, nil
}
