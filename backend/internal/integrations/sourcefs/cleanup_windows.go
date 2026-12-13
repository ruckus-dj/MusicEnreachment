package sourcefs

import (
	"context"
	"errors"
	"io/fs"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"golang.org/x/sys/windows"
)

func (d *windowsOutputDir) removeRegisteredVersion(ctx context.Context, name string, expected fileversion.Stamp) error {
	// Deny other deletes/renames while observing and deleting the artifact.
	err := d.removeRegularVersion(ctx, name, expected, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	if isWindowsCleanupMissing(err) {
		return errors.Join(fs.ErrNotExist, err)
	}
	return err
}

func isWindowsCleanupMissing(err error) bool {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return true
	}
	var status windows.NTStatus
	return errors.As(err, &status) && (status == windows.STATUS_OBJECT_NAME_NOT_FOUND || status == windows.STATUS_OBJECT_PATH_NOT_FOUND)
}
