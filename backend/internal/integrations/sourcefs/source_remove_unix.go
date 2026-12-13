//go:build linux || darwin

package sourcefs

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"golang.org/x/sys/unix"
)

func (d *unixDirectory) removeSourceLeaf(ctx context.Context, name string, expected fileversion.Stamp) (SourceRemovalOutcome, error) {
	if err := validateComponent(name); err != nil {
		return SourceRemovalUnresolved, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return SourceRemovalUnresolved, err
	}
	if d.closed {
		return SourceRemovalUnresolved, os.ErrClosed
	}

	fd := int(d.file.Fd())
	var stat unix.Stat_t
	if err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SourceRemovalMissingLeaf, err
		}
		return SourceRemovalUnresolved, err
	}
	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return SourceRemovalUnresolved, ErrLink
	case unix.S_IFREG:
	default:
		return SourceRemovalUnresolved, ErrNotRegular
	}
	mtime := time.Unix(int64(stat.Mtim.Sec), int64(stat.Mtim.Nsec))
	if !fileversion.Same(stat.Size, mtime, expected.SizeBytes, expected.MTime) {
		return SourceRemovalUnresolved, ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		return SourceRemovalUnresolved, err
	}
	if err := unix.Unlinkat(fd, name, 0); err != nil {
		return SourceRemovalUnresolved, err
	}
	return SourceRemovalRemoved, nil
}
