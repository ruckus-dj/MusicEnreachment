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
		if ctxErr := ctx.Err(); ctxErr != nil {
			return SourceRemovalNotRemoved, ctxErr
		}
		return windowsSourceLookupFailure(err)
	}

	file := os.NewFile(uintptr(h), name)
	if file == nil {
		return SourceRemovalNotRemoved, errors.Join(ErrNotRegular, d.closeHandle(h))
	}
	defer func() {
		if err := file.Close(); err != nil {
			if outcome == SourceRemovalRemoved {
				outcome = SourceRemovalUncertain
			}
			resultErr = errors.Join(resultErr, err)
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return SourceRemovalNotRemoved, err
	}
	if !info.Mode().IsRegular() {
		return SourceRemovalNotRemoved, ErrNotRegular
	}
	if !expected.Matches(info) {
		return SourceRemovalNotRemoved, ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		return SourceRemovalNotRemoved, err
	}
	if err := markWindowsDelete(h); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return SourceRemovalNotRemoved, err
		}
		return SourceRemovalUncertain, err
	}
	return SourceRemovalRemoved, nil
}

func windowsSourceLookupFailure(err error) (SourceRemovalOutcome, error) {
	// The native helper preserves NTStatus alongside os.ErrNotExist, which is
	// also used for path failures that cannot establish terminal absence.
	switch {
	case errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND):
		return SourceRemovalMissingLeaf, err
	case errors.Is(err, windows.STATUS_OBJECT_PATH_NOT_FOUND):
		return SourceRemovalNotRemoved, sourceRemovalPathError(err)
	default:
		return SourceRemovalNotRemoved, err
	}
}
