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
		return SourceRemovalNotRemoved, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return SourceRemovalNotRemoved, err
	}
	if d.closed {
		return SourceRemovalNotRemoved, os.ErrClosed
	}

	fd := int(d.file.Fd())
	var stat unix.Stat_t
	if err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return SourceRemovalNotRemoved, ctxErr
		}
		if errors.Is(err, unix.ENOENT) {
			return SourceRemovalMissingLeaf, err
		}
		return SourceRemovalNotRemoved, err
	}
	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return SourceRemovalNotRemoved, ErrLink
	case unix.S_IFREG:
	default:
		return SourceRemovalNotRemoved, ErrNotRegular
	}
	mtime := time.Unix(int64(stat.Mtim.Sec), int64(stat.Mtim.Nsec))
	if !fileversion.Same(stat.Size, mtime, expected.SizeBytes, expected.MTime) {
		return SourceRemovalNotRemoved, ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		return SourceRemovalNotRemoved, err
	}
	if err := unix.Unlinkat(fd, name, 0); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return SourceRemovalNotRemoved, err
		}
		if errors.Is(err, unix.EROFS) {
			// A read-only filesystem also rejects the mutation.
			return SourceRemovalNotRemoved, errors.Join(err, os.ErrPermission)
		}
		// In particular, ENOENT here is a race after a successful lookup,
		// not evidence of initial leaf absence.
		return SourceRemovalUncertain, err
	}
	return SourceRemovalRemoved, nil
}
